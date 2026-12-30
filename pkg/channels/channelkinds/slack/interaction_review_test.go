package slack

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// fakeReviewer answers the click-time "may this person see the request" check.
type fakeReviewer struct {
	answer  channelkinds.InteractionReviewAnswer
	err     error
	queries []channelkinds.InteractionReviewQuery
}

func (f *fakeReviewer) ReviewInteraction(_ context.Context, q channelkinds.InteractionReviewQuery) (channelkinds.InteractionReviewAnswer, error) {
	f.queries = append(f.queries, q)
	return f.answer, f.err
}

// privateReply is one message sent to a clicker through a response_url.
type privateReply struct {
	url  string
	body map[string]any
}

// reviewClick is a click on a public note's Review button.
func reviewClick(userID, requestRef, category string) slackapi.InteractionCallback {
	cb := slackapi.InteractionCallback{
		Type:        slackapi.InteractionTypeBlockActions,
		TriggerID:   "trigger-1",
		ResponseURL: testResponseURL,
		User:        slackapi.User{ID: userID},
		ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{
			ActionID: noteReviewActionID,
			Value:    encodeInteractionReviewButtonValue(requestRef, category, "default/sess-1"),
		}}},
	}
	cb.Container.ChannelID = "CHAN"
	return cb
}

// newReviewListener builds a listener whose modal opens are recorded and whose
// private replies are captured rather than sent.
func newReviewListener(t *testing.T, reviewer channelkinds.InteractionReviewer) (*slackListener, func() []slackapi.ModalViewRequest, *[]privateReply) {
	t.Helper()
	api, recorded := recordingViewsOpenAPI(t)
	// The recorder answers every Slack method, so it also sees the users.info
	// call that resolves the clicker; only calls that carried a view count.
	openedViews := func() []slackapi.ModalViewRequest {
		var views []slackapi.ModalViewRequest
		for _, v := range recorded() {
			if v.Type != "" {
				views = append(views, v)
			}
		}
		return views
	}
	replies := &[]privateReply{}
	l := &slackListener{
		api:                 api,
		ephemeralClient:     &fakeSlackClient{},
		idents:              NewIdentityCache(8),
		interactionDelivery: newInteractionDeliveryStore(),
		deps:                channelkinds.Deps{InteractionReviewer: reviewer},
		responseURLPoster: func(_ context.Context, url string, body any) error {
			m, ok := body.(map[string]any)
			require.True(t, ok, "response_url body is a JSON object")
			*replies = append(*replies, privateReply{url: url, body: m})
			return nil
		},
	}
	return l, openedViews, replies
}

// TestReviewClick verifies the Review button's whole contract: a clicker who
// could decide the request is shown its full card in a modal, and anybody
// else is told why not, privately, and shown none of it.
func TestReviewClick(t *testing.T) {
	withRealCategories(t)
	const requestRef = "r1"
	request := noteCarryingRequest(t, categories.ToolApproval, "U_APPROVER")
	request.RequestRef = requestRef
	otherRequest := request
	otherRequest.RequestRef = "some-other-request"

	allowed := channelkinds.InteractionReviewAnswer{Allowed: true}
	cases := []struct {
		name string
		// reviewer is the eligibility answer; nil means no reviewer is wired.
		reviewer *fakeReviewer
		// cached is the request this process still remembers, if any.
		cached *channelevents.InteractionRequestPayload
		// clicks is how many times Review is pressed.
		clicks int
		// wantModals is how many modals open across those clicks.
		wantModals int
		// wantReply must appear in the private reply to a refused clicker.
		wantReply string
		// wantNoRequestState says the reply must say nothing about what
		// became of the request: no person, no outcome.
		wantNoRequestState bool
		wantErr            bool
	}{
		{
			name:     "eligible clicker, request cached: the card opens in a modal",
			reviewer: &fakeReviewer{answer: allowed}, cached: &request,
			clicks: 1, wantModals: 1,
		},
		{
			name:     "eligible clicker presses Review twice: the card opens each time",
			reviewer: &fakeReviewer{answer: allowed}, cached: &request,
			clicks: 2, wantModals: 2,
		},
		{
			name:     "eligible clicker, nothing cached, durable record exists (after a restart): the card opens from the record",
			reviewer: &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{Allowed: true, Request: &request}},
			clicks:   1, wantModals: 1,
		},
		{
			name:     "eligible clicker, nothing cached and nothing stored: told the request is no longer available",
			reviewer: &fakeReviewer{answer: allowed},
			clicks:   1, wantReply: "no longer available",
		},
		{
			name: "clicker without standing: the generic refusal, privately, no modal and nothing about the request",
			reviewer: &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{
				Class: "not_authorized", Reason: "you can't review this request",
			}},
			cached: &request,
			clicks: 1, wantReply: "You can't review this request", wantNoRequestState: true,
		},
		{
			name: "clicker with standing, request already resolved: told who resolved it, no modal",
			reviewer: &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{
				Class: "already_resolved", Reason: "already resolved", OriginalOutcome: "approved",
				OriginalDecider: &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: "U_EARLIER"},
			}},
			cached: &request,
			clicks: 1, wantReply: "already approved by <@U_EARLIER>",
		},
		{
			name: "stale button on a superseded note, nothing remembered, request since resolved: told it is resolved, nothing opens or changes",
			reviewer: &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{
				Class: "already_resolved", Reason: "already resolved",
			}},
			clicks: 1, wantReply: "Already decided",
		},
		{
			name:     "eligibility check fails: told to try again, no modal, error returned",
			reviewer: &fakeReviewer{err: errors.New("authorization service unreachable")}, cached: &request,
			clicks: 1, wantReply: "click Review again", wantErr: true,
		},
		{
			name:   "no reviewer wired: refused, no modal",
			cached: &request,
			clicks: 1, wantReply: "can't be opened from this message",
		},
		{
			name:     "cached request is a different one from the button's: refused, no modal",
			reviewer: &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{Allowed: true, Request: &otherRequest}},
			clicks:   1, wantReply: "no longer available",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Declared as the interface: a nil *fakeReviewer assigned straight
			// into Deps would be a non-nil interface holding a nil pointer.
			var reviewer channelkinds.InteractionReviewer
			if tc.reviewer != nil {
				reviewer = tc.reviewer
			}
			l, openedViews, replies := newReviewListener(t, reviewer)
			if tc.cached != nil {
				l.interactionDelivery.recordRequest(requestRef, *tc.cached)
			}

			for range tc.clicks {
				handled, err := l.handleInteractionReviewClick(context.Background(), reviewClick("U_CLICKER", requestRef, categories.ToolApproval))
				assert.True(t, handled, "a Review click is always claimed")
				if tc.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}

			views := openedViews()
			require.Len(t, views, tc.wantModals, "modals opened")
			if tc.reviewer != nil {
				require.Len(t, tc.reviewer.queries, tc.clicks, "eligibility is checked on every click")
				q := tc.reviewer.queries[0]
				assert.Equal(t, requestRef, q.RequestRef)
				assert.Equal(t, categories.ToolApproval, q.Category)
				assert.Equal(t, channelevents.SessionRef{Namespace: "default", Name: "sess-1"}, q.Session)
				assert.Equal(t, identity.RawExternalID("U_CLICKER"), q.Clicker.ExternalID, "the clicker is who is checked")
			}

			if tc.wantModals > 0 {
				assert.Empty(t, *replies, "an opened card needs no private reply")
				for _, view := range views {
					assert.Equal(t, interactionReviewModalCallbackID, view.CallbackID)
					rendered := blocksJSON(t, view.Blocks.BlockSet)
					for _, want := range []string{privateBody, privateField, privateExcerpt, privateArgs, `"action_id":"approve"`, `"action_id":"deny"`} {
						assert.Contains(t, rendered, want, "the modal shows the full card and its decision")
					}
					var md interactionReviewMetadata
					require.NoError(t, json.Unmarshal([]byte(view.PrivateMetadata), &md))
					assert.Equal(t, testResponseURL, md.ResponseURL, "the modal remembers the note click's response_url")
				}
				return
			}

			assert.Empty(t, *replies, "the answer is not sent through the response_url when its conversation is known")
			ephemerals := l.ephemeralClient.(*fakeSlackClient).snapshotEphemeralCalls()
			require.Len(t, ephemerals, tc.clicks, "a refused clicker is always answered, privately")
			reply := ephemerals[0]
			assert.Equal(t, "CHAN", reply.channelID, "in the conversation the note is in")
			assert.Equal(t, "U_CLICKER", reply.userID, "to the clicker only")
			text := msgOptionText(t, reply.channelID, reply.options) + unescapedBlocksJSON(t, reply.options)
			assert.Contains(t, text, tc.wantReply)
			for _, private := range privateCardStrings {
				assert.NotContains(t, text, private, "a refusal reveals none of the card")
			}
			if tc.wantNoRequestState {
				for _, leak := range []string{"<@", "resolved", "approved", "denied", "expired"} {
					assert.NotContains(t, text, leak, "a clicker without standing learns nothing of the request's state")
				}
			}
		})
	}
}

// TestReviewClickIgnoresOtherButtons verifies the handler claims only its own
// button, so a decision or Show-Details click still reaches its own handler.
func TestReviewClickIgnoresOtherButtons(t *testing.T) {
	l, openedViews, replies := newReviewListener(t, &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{Allowed: true}})
	cb := reviewClick("U_CLICKER", "r1", categories.ToolApproval)
	cb.ActionCallback.BlockActions[0].ActionID = "approve"
	cb.ActionCallback.BlockActions[0].Value = encodeInteractionButtonValue("r1", "approve", categories.ToolApproval, "default/sess-1")

	handled, err := l.handleInteractionReviewClick(context.Background(), cb)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Empty(t, openedViews())
	assert.Empty(t, *replies)
}

// TestDecisionFromTheReviewModal verifies a decision made inside the review
// modal is published as an ordinary decision — so the pipe re-checks the
// decider's standing — carrying the note click's response_url, and that the
// modal's buttons are then taken away.
func TestDecisionFromTheReviewModal(t *testing.T) {
	l, viewsSent, _ := newReviewListener(t, nil)
	pub := &recordingNATSPub{}
	l.deps.NATSPublish = pub.Publish

	md, err := json.Marshal(interactionReviewMetadata{ResponseURL: testResponseURL})
	require.NoError(t, err)
	cb := slackapi.InteractionCallback{
		Type: slackapi.InteractionTypeBlockActions,
		User: slackapi.User{ID: "U_CLICKER"},
		ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{
			ActionID: "approve",
			Value:    encodeInteractionButtonValue("r1", "approve", categories.ToolApproval, "default/sess-1"),
		}}},
	}
	cb.View.ID = "V_REVIEW"
	cb.View.CallbackID = interactionReviewModalCallbackID
	cb.View.PrivateMetadata = string(md)

	handled, err := l.handleInteractionDecisionClick(context.Background(), cb)
	require.NoError(t, err)
	require.True(t, handled)

	require.Len(t, pub.published, 1, "one decision published")
	var env channelevents.Envelope
	require.NoError(t, json.Unmarshal(pub.published[0].body, &env))
	require.Equal(t, channelevents.KindInteractionDecision, env.Kind)
	var decision channelevents.InteractionDecisionPayload
	require.NoError(t, json.Unmarshal(env.Payload, &decision))
	assert.Equal(t, "r1", decision.RequestRef)
	assert.Equal(t, "approve", decision.ActionID)
	assert.Equal(t, identity.RawExternalID("U_CLICKER"), decision.Decider.ExternalID, "the decider is whoever pressed the modal's button")
	assert.Equal(t, testResponseURL, decision.ResponseRef, "the decision borrows the note click's response_url")

	views := viewsSent()
	require.Len(t, views, 1, "the modal is replaced once the decision is on its way")
	assert.NotContains(t, blocksJSON(t, views[0].Blocks.BlockSet), `"action_id":"approve"`, "its buttons are gone")
}

// TestDecisionResponseRef verifies where a decision click's response_url comes
// from, that a view other than the review modal can never supply one, and
// that metadata which cannot be read is logged rather than silently dropped.
func TestDecisionResponseRef(t *testing.T) {
	md, err := json.Marshal(interactionReviewMetadata{ResponseURL: testResponseURL})
	require.NoError(t, err)
	cases := []struct {
		name       string
		clickURL   string
		callbackID string
		metadata   string
		want       string
		// wantLogged must appear in the log; empty means nothing is logged.
		wantLogged []string
	}{
		{name: "click on a message: its own response_url", clickURL: "https://hooks.slack.com/actions/own", want: "https://hooks.slack.com/actions/own"},
		{name: "click in the review modal: the note click's response_url", callbackID: interactionReviewModalCallbackID, metadata: string(md), want: testResponseURL},
		{name: "click in some other modal: none", callbackID: "some_other_view", metadata: string(md), want: ""},
		{name: "review modal with malformed metadata: none, and the failure is logged with the view and the clicker",
			callbackID: interactionReviewModalCallbackID, metadata: "{not json", want: "",
			wantLogged: []string{"modal metadata is unreadable", `"callbackID"="` + interactionReviewModalCallbackID + `"`, `"clicker"="U_CLICKER"`, `"err"=`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged strings.Builder
			ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) {
				logged.WriteString(args)
				logged.WriteString("\n")
			}, funcr.Options{}))

			cb := slackapi.InteractionCallback{ResponseURL: tc.clickURL, User: slackapi.User{ID: "U_CLICKER"}}
			cb.View.CallbackID = tc.callbackID
			cb.View.PrivateMetadata = tc.metadata
			assert.Equal(t, tc.want, decisionResponseRef(ctx, cb))
			if len(tc.wantLogged) == 0 {
				assert.Empty(t, logged.String(), "nothing to report")
			}
			for _, want := range tc.wantLogged {
				assert.Contains(t, logged.String(), want)
			}
		})
	}
}

// TestReviewModalSplitsAnOversizedCard verifies a card too long for Slack
// still opens. One oversized section, or one block too many, fails the whole
// modal — and an approver who cannot open the card cannot decide — so a long
// section is split, and a request too long even then is shortened with a
// notice, never at the cost of the buttons.
func TestReviewModalSplitsAnOversizedCard(t *testing.T) {
	withRealCategories(t)
	wordsOf := func(runes int) string {
		var b strings.Builder
		for b.Len() < runes {
			b.WriteString("word ")
		}
		return b.String()
	}
	cases := []struct {
		name string
		// bodyRunes is how long the card's body is.
		bodyRunes     int
		wantShortened bool
	}{
		{name: "body of a few sections: split across sections, nothing left out", bodyRunes: 3 * slackSectionMaxRunes},
		{name: "body of more than a hundred sections: shortened to fit, with a notice, buttons kept last",
			bodyRunes: 130 * slackSectionMaxRunes, wantShortened: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := noteCarryingRequest(t, categories.ToolApproval, "U_APPROVER")
			request.Body = wordsOf(tc.bodyRunes)

			view, err := buildInteractionReviewModal(request, "default/sess-1", testResponseURL, clickTarget{})
			require.NoError(t, err)
			blocks := view.Blocks.BlockSet

			require.LessOrEqual(t, len(blocks), slackModalMaxBlocks, "the modal stays within Slack's block limit")
			sections := 0
			for _, b := range blocks {
				sec, ok := b.(*slackapi.SectionBlock)
				if !ok || sec.Text == nil {
					continue
				}
				sections++
				assert.LessOrEqual(t, len([]rune(sec.Text.Text)), slackSectionTextLimit, "every section fits Slack's limit")
			}
			assert.Greater(t, sections, 3, "the long body is spread over several sections")

			last, ok := blocks[len(blocks)-1].(*slackapi.ActionBlock)
			require.True(t, ok, "the action buttons are the last block")
			assert.Len(t, last.Elements.ElementSet, 2, "Approve and Deny are both still offered")

			rendered := blocksJSON(t, blocks)
			assert.Equal(t, tc.wantShortened, strings.Contains(rendered, "too long to show in full"), "shortened notice")
			assert.Contains(t, rendered, privateArgs, "the details are kept")
		})
	}
}

// TestReviewModalKeepsTheCardWhenTheDetailsAloneFillIt verifies the block
// budget never spends itself entirely on details: the card's first block — the
// lead and the start of the body, what is actually being decided — is kept
// however long the details are, the buttons stay last, and the total stays
// within Slack's limit.
func TestReviewModalKeepsTheCardWhenTheDetailsAloneFillIt(t *testing.T) {
	section := func(text string) slackapi.Block {
		return slackapi.NewSectionBlock(slackapi.NewTextBlockObject(slackapi.MarkdownType, text, false, false), nil, nil)
	}
	manyOf := func(prefix string, n int) []slackapi.Block {
		out := make([]slackapi.Block, n)
		for i := range out {
			out[i] = section(prefix)
		}
		return out
	}
	actions := []slackapi.Block{slackapi.NewActionBlock("interaction_actions",
		slackapi.NewButtonBlockElement("approve", "v", slackapi.NewTextBlockObject(slackapi.PlainTextType, "Approve", false, false)))}
	cases := []struct {
		name         string
		card         []slackapi.Block
		details      []slackapi.Block
		wantCardKept int
	}{
		{name: "one-block card, details past the limit: the card's block is kept, details are cut",
			card: []slackapi.Block{section("THE-CARD")}, details: manyOf("detail", 120), wantCardKept: 1},
		{name: "long card, details past the limit: the card's first block is kept",
			card: manyOf("THE-CARD", 40), details: manyOf("detail", 120), wantCardKept: 1},
		{name: "no card at all, details past the limit: details fill the room",
			details: manyOf("detail", 120), wantCardKept: 0},
		{name: "everything fits: nothing is cut",
			card: manyOf("THE-CARD", 3), details: manyOf("detail", 5), wantCardKept: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blocks := fitReviewModalBlocks(tc.card, tc.details, actions)

			require.LessOrEqual(t, len(blocks), slackModalMaxBlocks)
			_, ok := blocks[len(blocks)-1].(*slackapi.ActionBlock)
			assert.True(t, ok, "the action buttons are the last block")
			assert.Equal(t, tc.wantCardKept, strings.Count(blocksJSON(t, blocks), "THE-CARD"), "card blocks kept")
			if tc.wantCardKept > 0 {
				first, ok := blocks[0].(*slackapi.SectionBlock)
				require.True(t, ok)
				assert.Equal(t, "THE-CARD", first.Text.Text, "the card comes first")
			}
		})
	}
}

// TestNonApproverClickOnANoteDecisionButton follows a decision button that
// sits on a public note through the Slack kind when somebody who may not
// decide presses it: the click is published as that person's decision
// carrying the note's own response_url, and the decision pipe's refusal comes
// back to them alone — the note, which everybody else still needs, is neither
// replaced nor edited, and the request stays pending. (That the pipe does
// refuse such a click, and resolves nothing, is covered beside the pipe.)
func TestNonApproverClickOnANoteDecisionButton(t *testing.T) {
	withRealCategories(t)
	const (
		admin     = "U_ADMIN"
		bystander = "U_BYSTANDER"
	)

	// The note goes up, carrying Approve and Deny for the conversation.
	bodies, srv := newResponseURLServer(t)
	defer srv.Close()
	fc := &fakeSlackClient{}
	sender := &interactionSender{
		client: fc, httpClient: responseURLClient(srv), delivery: newInteractionDeliveryStore(),
		members: &fakeChannelMembers{members: []string{admin, bystander}}, membersFingerprint: t.Name(),
	}
	request := noteCarryingRequest(t, categories.StartApproval, admin)
	_, err := sender.Send(context.Background(), sessionWithChannel("CHAN", "1700000000.000001"),
		interactionEnvelope(t, channelevents.KindInteractionRequest, request))
	require.NoError(t, err, "send the request")
	require.Len(t, publicPosts(t, fc, "CHAN"), 1, "the note is posted")

	var approveValue string
	for _, el := range notePromptActions(request, "default/sess-1") {
		if btn, ok := el.(*slackapi.ButtonBlockElement); ok && btn.ActionID == "approve" {
			approveValue = btn.Value
		}
	}
	require.NotEmpty(t, approveValue, "the note carries an Approve button")

	// A bystander presses it.
	l, _, _ := newReviewListener(t, nil)
	pub := &recordingNATSPub{}
	l.deps.NATSPublish = pub.Publish
	click := slackapi.InteractionCallback{
		Type:        slackapi.InteractionTypeBlockActions,
		ResponseURL: testResponseURL,
		User:        slackapi.User{ID: bystander},
		ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{
			{ActionID: "approve", Value: approveValue},
		}},
	}
	handled, err := l.handleInteractionDecisionClick(context.Background(), click)
	require.NoError(t, err)
	require.True(t, handled)
	require.Len(t, pub.published, 1, "the click is handed to the decision pipe, which is what checks standing")
	var env channelevents.Envelope
	require.NoError(t, json.Unmarshal(pub.published[0].body, &env))
	var decision channelevents.InteractionDecisionPayload
	require.NoError(t, json.Unmarshal(env.Payload, &decision))
	assert.Equal(t, identity.RawExternalID(bystander), decision.Decider.ExternalID, "as the decision of whoever clicked")
	assert.Equal(t, categories.StartApproval, decision.Category)

	// The pipe refuses it, addressed to that clicker and that click.
	_, err = sender.Send(context.Background(), sessionWithChannel("CHAN", "1700000000.000001"),
		interactionEnvelope(t, channelevents.KindInteractionDecisionRejected, channelevents.InteractionDecisionRejectedPayload{
			RequestRef: decision.RequestRef, Category: decision.Category,
			Clicker: decision.Decider, ResponseRef: decision.ResponseRef,
			Class: "not_authorized", Reason: "only a platform admin can decide this request",
		}))
	require.NoError(t, err, "render the refusal")

	replies := bodies.values()
	require.Len(t, replies, 1, "one reply, to the clicker")
	assert.Contains(t, replies[0], `"response_type":"ephemeral"`, "visible to them only")
	assert.Contains(t, replies[0], `"replace_original":false`, "the note is not replaced")
	assert.Contains(t, replies[0], "You can't decide this request")
	assert.Empty(t, fc.updatedRefs, "the note is not edited")
	_, noteRef, ok := sender.delivery.get(request.RequestRef)
	require.True(t, ok, "the request is still pending")
	assert.Equal(t, "CHAN", noteRef.ChannelID, "and its note is still the one a real admin acts from")
}
