package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// threadTSOf returns the thread_ts a recorded ephemeral was posted with.
func threadTSOf(t *testing.T, call postEphemeralCall) string {
	t.Helper()
	_, vals, err := slackapi.UnsafeApplyMsgOptions("test-token", call.channelID, "http://test.invalid/", call.options...)
	require.NoError(t, err)
	return vals.Get("thread_ts")
}

// TestReviewRefusalIsAnsweredInTheClickedThread verifies where the private
// answer to a refused Review click goes. Slack shows a response_url ephemeral
// for a click inside a thread at channel level, outside the thread the person
// is looking at, so the answer is posted with chat.postEphemeral in the
// clicked conversation — in its thread when the note is a reply there — and
// the response_url is only the fallback for a click whose conversation is not
// known. The answer is a small card carrying only the fixed refusal.
func TestReviewRefusalIsAnsweredInTheClickedThread(t *testing.T) {
	withRealCategories(t)
	cases := []struct {
		name      string
		container slackapi.Container
		// ephemeralErr makes the in-conversation post fail.
		ephemeralErr error
		wantThread   string
		// wantFallback says the answer went through the response_url instead.
		wantFallback bool
	}{
		{name: "note is a reply in a thread: posted privately in that thread",
			container: slackapi.Container{ChannelID: "CHAN", MessageTs: "2.2", ThreadTs: "1.0"}, wantThread: "1.0"},
		{name: "note is at the top of the channel: posted privately in the channel, not in a thread",
			container: slackapi.Container{ChannelID: "CHAN", MessageTs: "2.2"}},
		{name: "note is itself a thread's parent: posted privately beside it, not inside its thread",
			container: slackapi.Container{ChannelID: "CHAN", MessageTs: "2.2", ThreadTs: "2.2"}},
		{name: "conversation unknown: falls back to the click's response_url",
			wantFallback: true},
		{name: "posting in the conversation fails: falls back to the click's response_url",
			container:    slackapi.Container{ChannelID: "CHAN", MessageTs: "2.2", ThreadTs: "1.0"},
			ephemeralErr: errors.New("channel_not_found"), wantFallback: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _, replies := newReviewListener(t, &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{
				Class: "not_authorized", Reason: "you are not an owner of the affected resource",
			}})
			fc := l.ephemeralClient.(*fakeSlackClient)
			fc.postEphemeralErr = tc.ephemeralErr
			cb := reviewClick("U_BYSTANDER", "r1", categories.ToolApproval)
			cb.Container = tc.container

			handled, err := l.handleInteractionReviewClick(context.Background(), cb)
			require.NoError(t, err)
			require.True(t, handled)

			var text, blocks string
			if tc.wantFallback {
				require.Len(t, *replies, 1, "answered through the response_url")
				reply := (*replies)[0]
				assert.Equal(t, testResponseURL, reply.url)
				assert.Equal(t, "ephemeral", reply.body["response_type"])
				assert.Equal(t, false, reply.body["replace_original"])
				text, _ = reply.body["text"].(string)
				raw, err := json.Marshal(reply.body["blocks"])
				require.NoError(t, err)
				blocks = string(raw)
			} else {
				ephemerals := fc.snapshotEphemeralCalls()
				require.Len(t, ephemerals, 1, "answered privately in the conversation")
				assert.Empty(t, *replies, "and not through the response_url")
				call := ephemerals[0]
				assert.Equal(t, "CHAN", call.channelID)
				assert.Equal(t, "U_BYSTANDER", call.userID)
				assert.Equal(t, tc.wantThread, threadTSOf(t, call), "thread_ts")
				text = msgOptionText(t, call.channelID, call.options)
				blocks = unescapedBlocksJSON(t, call.options)
			}

			assert.Contains(t, blocks, `"type":"container"`, "drawn as a card in the approval cards' shape")
			assert.Contains(t, blocks, "You can't review this request")
			assert.Contains(t, blocks, "Only the people who can approve it can open it.")
			assert.Contains(t, text, "You can't review this request", "with a plain copy for notifications")
			for _, leak := range []string{"owner of the affected resource", "<@", "resolved", "approved", "expired"} {
				assert.NotContains(t, text+blocks, leak, "nothing about the request or why the check failed")
			}
		})
	}
}

// TestRefusedDecisionIsAnsweredWhereItWasClicked follows a decision click
// through the listener and the refusal back through the sender: the listener
// remembers where the click was made, and the sender posts the refusal there
// privately. A click in the review modal answers in the thread of the note
// that opened the modal. With nothing remembered the response_url is used.
func TestRefusedDecisionIsAnsweredWhereItWasClicked(t *testing.T) {
	withRealCategories(t)
	note := clickTarget{ChannelID: "CHAN", ThreadTS: "1.0"}
	modalMetadata, err := json.Marshal(interactionReviewMetadata{ResponseURL: testResponseURL, Note: note})
	require.NoError(t, err)

	cases := []struct {
		name  string
		click func(cb *slackapi.InteractionCallback)
		// forget drops what the listener remembered before the refusal.
		forget      bool
		class       string
		decider     *channelevents.ExternalIdentity
		wantChannel string
		wantThread  string
		wantText    string
		wantAbsent  []string
	}{
		{name: "decision on a note in a thread, clicker without standing: the fixed refusal, privately in the thread",
			click: func(cb *slackapi.InteractionCallback) {
				cb.Container = slackapi.Container{ChannelID: "CHAN", MessageTs: "2.2", ThreadTs: "1.0"}
			},
			class: "not_authorized", wantChannel: "CHAN", wantThread: "1.0",
			wantText: "You can't decide this request", wantAbsent: []string{"<@", "approved"}},
		{name: "decision in the review modal: answered in the thread of the note that opened it",
			click: func(cb *slackapi.InteractionCallback) {
				cb.ResponseURL = ""
				cb.View.ID = "V1"
				cb.View.CallbackID = interactionReviewModalCallbackID
				cb.View.PrivateMetadata = string(modalMetadata)
			},
			class: "expired", wantChannel: "CHAN", wantThread: "1.0", wantText: "This request expired"},
		{name: "decision on a direct message, clicker with standing, already decided: told who decided, in the DM",
			click: func(cb *slackapi.InteractionCallback) {
				cb.Container = slackapi.Container{ChannelID: "DOWNER", MessageTs: "5.5"}
			},
			class:       "already_resolved",
			decider:     &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: "U_EARLIER"},
			wantChannel: "DOWNER", wantText: "already approved by <@U_EARLIER>"},
		{name: "nothing remembered about the click: falls back to its response_url",
			click: func(cb *slackapi.InteractionCallback) {
				cb.Container = slackapi.Container{ChannelID: "CHAN", MessageTs: "2.2", ThreadTs: "1.0"}
			},
			forget: true, class: "not_authorized", wantText: "You can't decide this request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The listener and the sender share one store, as they do in a
			// running process.
			store := newInteractionDeliveryStore()
			l, _, _ := newReviewListener(t, nil)
			l.interactionDelivery = store
			pub := &recordingNATSPub{}
			l.deps.NATSPublish = pub.Publish
			cb := slackapi.InteractionCallback{
				Type: slackapi.InteractionTypeBlockActions, ResponseURL: testResponseURL, User: slackapi.User{ID: "U_CLICKER"},
				ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{
					ActionID: "approve", Value: encodeInteractionButtonValue("r1", "approve", categories.ToolApproval, "default/sess-1"),
				}}},
			}
			tc.click(&cb)
			handled, err := l.handleInteractionDecisionClick(context.Background(), cb)
			require.NoError(t, err)
			require.True(t, handled)
			require.Len(t, pub.published, 1)
			var env channelevents.Envelope
			require.NoError(t, json.Unmarshal(pub.published[0].body, &env))
			var decision channelevents.InteractionDecisionPayload
			require.NoError(t, json.Unmarshal(env.Payload, &decision))
			if tc.forget {
				store = newInteractionDeliveryStore()
			}

			bodies, srv := newResponseURLServer(t)
			defer srv.Close()
			fc := &fakeSlackClient{}
			sender := &interactionSender{client: fc, httpClient: responseURLClient(srv), delivery: store}
			outcome := ""
			if tc.decider != nil {
				outcome = channelevents.OutcomeApproved
			}
			_, err = sender.Send(context.Background(), sessionWithChannel("CHAN", "1.0"),
				interactionEnvelope(t, channelevents.KindInteractionDecisionRejected, channelevents.InteractionDecisionRejectedPayload{
					RequestRef: decision.RequestRef, Category: decision.Category, Clicker: decision.Decider,
					ResponseRef: decision.ResponseRef, Class: tc.class, Reason: "only a platform admin can decide this request",
					OriginalDecider: tc.decider, OriginalOutcome: outcome,
				}))
			require.NoError(t, err)

			var rendered string
			if tc.wantChannel == "" {
				require.Len(t, bodies.values(), 1, "answered through the response_url")
				assert.Empty(t, fc.postEphemeralCalls)
				rendered = bodies.values()[0]
			} else {
				ephemerals := fc.snapshotEphemeralCalls()
				require.Len(t, ephemerals, 1, "answered privately in the conversation")
				assert.Empty(t, bodies.values(), "and not through the response_url")
				call := ephemerals[0]
				assert.Equal(t, tc.wantChannel, call.channelID)
				assert.Equal(t, "U_CLICKER", call.userID)
				assert.Equal(t, tc.wantThread, threadTSOf(t, call))
				rendered = unescapedBlocksJSON(t, call.options)
				assert.Contains(t, rendered, `"type":"container"`)
			}
			assert.Contains(t, rendered, tc.wantText)
			assert.NotContains(t, rendered, "platform admin", "the pipe's own wording is not passed on")
			for _, leak := range tc.wantAbsent {
				assert.NotContains(t, rendered, leak)
			}
			_, remembered := store.clicks.take(decision.ResponseRef, time.Now())
			assert.False(t, remembered, "what was remembered about the click is used once and forgotten")
		})
	}
}

// TestRefusedDecisionWithoutASlackClickIsNotADeliveryFailure verifies that a
// refused decision nobody clicked in Slack — one made with `oap session
// approve`, which carries no ResponseRef — is not reported as a failed
// delivery. Send's error is what marks the Channel undeliverable, and nothing
// is wrong with the Channel. A refusal that did come from a click, and whose
// answer could not be delivered, still errors.
func TestRefusedDecisionWithoutASlackClickIsNotADeliveryFailure(t *testing.T) {
	cases := []struct {
		name        string
		clicker     channelevents.ExternalIdentity
		responseRef string
		wantErr     bool
		wantPosts   int
	}{
		{name: "decision from the CLI, no ResponseRef: no error, nothing sent",
			clicker: channelevents.ExternalIdentity{Kind: identity.KindCLI, ExternalID: "someone@example.com"}},
		{name: "decision from a Slack click whose response_url fails: still an error",
			clicker:     channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: "U_CLICKER"},
			responseRef: testResponseURL, wantErr: true, wantPosts: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bodies := &capturedBodies{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				bodies.add(string(b))
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(srv.Close)

			fc := &fakeSlackClient{}
			sender := &interactionSender{client: fc, httpClient: responseURLClient(srv), delivery: newInteractionDeliveryStore()}
			_, err := sender.Send(context.Background(), sessionWithChannel("CHAN", "1.0"),
				interactionEnvelope(t, channelevents.KindInteractionDecisionRejected, channelevents.InteractionDecisionRejectedPayload{
					RequestRef: "r1", Category: categories.ToolApproval, Clicker: tc.clicker,
					ResponseRef: tc.responseRef, Class: "not_authorized",
				}))
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Len(t, bodies.values(), tc.wantPosts, "response_url POSTs")
			assert.Empty(t, fc.snapshotEphemeralCalls(), "no ephemeral posted")
			assert.Empty(t, fc.postMessageCalls, "no message posted")
		})
	}
}
