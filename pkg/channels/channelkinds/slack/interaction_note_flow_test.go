package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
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

// fakeChannelMembers answers conversations.members for presence tests.
type fakeChannelMembers struct {
	members []string
	err     error
	calls   []string
}

func (f *fakeChannelMembers) GetUsersInConversationContext(_ context.Context, params *slackapi.GetUsersInConversationParameters) ([]string, string, error) {
	f.calls = append(f.calls, params.ChannelID)
	if f.err != nil {
		return nil, "", f.err
	}
	return f.members, "", nil
}

// fakeDirectory answers the directory sync's recorded channel membership.
type fakeDirectory struct {
	members map[string][]string // subject-set ref → canonical ids
	err     error
	calls   []string
}

func (f *fakeDirectory) LookupSubjects(_ context.Context, ref string) ([]string, error) {
	f.calls = append(f.calls, ref)
	if f.err != nil {
		return nil, f.err
	}
	return f.members[ref], nil
}

func (f *fakeDirectory) CheckInteract(context.Context, string, string, identity.CanonicalUserID, bool) (bool, error) {
	return false, errors.New("fakeDirectory: CheckInteract is not part of presence")
}

// Strings that appear ONLY on the private card of privateApprovalRequest, each
// in a different slot, so a test can prove none of them reached a public post.
const (
	privateLead    = "PRIVATE-LEAD run the payroll export"
	privateBody    = "PRIVATE-BODY exports every salary"
	privateField   = "PRIVATE-FIELD quarter=Q3"
	privateExcerpt = "PRIVATE-EXCERPT please include bonuses"
	privateArgs    = "PRIVATE-ARGS"
	publicNoteCopy = "demo-agent is waiting for approval to run a tool."
)

var privateCardStrings = []string{privateLead, privateBody, privateField, privateExcerpt, privateArgs}

// noteCarryingRequest returns an approvers-scope request of the given category
// that posts a public note and whose card carries text in every private slot.
func noteCarryingRequest(t *testing.T, category string, slackIDs ...string) channelevents.InteractionRequestPayload {
	t.Helper()
	p := approvalRequestFor(category, slackIDs...)
	p.Lead = privateLead
	p.Body = privateBody
	p.Fields = []channelevents.InteractionField{{Label: "Arguments", Value: privateField}}
	p.Excerpt = &channelevents.InteractionExcerpt{Label: "Their message", Content: privateExcerpt}
	p.Details = toolApprovalDetailsJSON(t, channelevents.ToolApprovalDetails{
		Permission: "export", ResourceType: "payroll", ResourceID: "demo-org", ArgsJSON: `{"note":"` + privateArgs + `"}`,
	})
	p.Audience.PublicNote = true
	p.Audience.PublicNoteBody = publicNoteCopy
	return p
}

// syntheticCanonical is the canonical id the sender derives for a raw,
// email-less Slack approver — what a directory record must list for that
// approver to count as present.
func syntheticCanonical(t *testing.T, slackID string) string {
	t.Helper()
	canon, err := channelevents.ExternalIdentity{Kind: "slack", ExternalID: identity.RawExternalID(slackID)}.
		Principal().AllowSynthetic().Canonical()
	require.NoError(t, err)
	return canon.String()
}

// publicPosts returns the unescaped blocks JSON of every non-ephemeral message
// posted to channelID.
func publicPosts(t *testing.T, fc *fakeSlackClient, channelID string) []string {
	t.Helper()
	var out []string
	for _, call := range fc.postMessageCalls {
		if call.channelID == channelID {
			out = append(out, unescapedBlocksJSON(t, call.options))
		}
	}
	return out
}

// TestNoteCarryingRequestIsOfferedFromTheNote verifies what a request that
// posts a public note puts in front of people at delivery time: the note,
// carrying the decision or a review step as its category declares, and a
// direct message for exactly those approvers who are not positively known to
// be in the conversation. It never posts a private in-channel prompt, and the
// note never carries any of the card's own text.
func TestNoteCarryingRequestIsOfferedFromTheNote(t *testing.T) {
	const (
		present = "U_PRESENT"
		absent  = "U_ABSENT"
	)
	withRealCategories(t)

	missingScope := slackapi.SlackErrorResponse{Err: "missing_scope"}
	cases := []struct {
		name      string
		category  string
		channelID string
		approvers []string
		// slack answers conversations.members; nil means this app has no
		// client to ask with.
		slack *fakeChannelMembers
		// directory is the directory sync's record; nil means none is wired.
		directory *fakeDirectory
		// wantDMs are the approvers sent a direct message, in order.
		wantDMs []string
		// wantReview / wantDecisions say which buttons the note carries.
		wantReview    bool
		wantDecisions bool
		wantLogged    []string
		// wantSlackAsked says whether conversations.members was called.
		wantSlackAsked bool
	}{
		{
			name:     "private card, approver in the channel per Slack: note carries only Review, no direct message",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present},
			slack:      &fakeChannelMembers{members: []string{present, "U_SOMEBODY"}},
			wantReview: true, wantSlackAsked: true,
		},
		{
			name:     "private card, approver not in the channel per Slack: note carries Review, approver gets a direct message",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{absent},
			slack:   &fakeChannelMembers{members: []string{"U_SOMEBODY"}},
			wantDMs: []string{absent}, wantReview: true, wantSlackAsked: true,
		},
		{
			name:     "private card, mixed approvers: only the one outside the channel gets a direct message",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present, absent},
			slack:   &fakeChannelMembers{members: []string{present}},
			wantDMs: []string{absent}, wantReview: true, wantSlackAsked: true,
		},
		{
			name:     "join request (private card, no durable copy), owner in the channel: note carries Review, and the owner is also sent the card directly",
			category: categories.PermissionRequest, channelID: "CHAN", approvers: []string{present},
			slack:   &fakeChannelMembers{members: []string{present}},
			wantDMs: []string{present}, wantReview: true,
		},
		{
			name:     "start request (public card), admin in the channel: note carries Approve and Deny, no direct message",
			category: categories.StartApproval, channelID: "CHAN", approvers: []string{present},
			slack:         &fakeChannelMembers{members: []string{present}},
			wantDecisions: true, wantSlackAsked: true,
		},
		{
			name:     "start request (public card), admin not in the channel: note carries Approve and Deny, admin gets a direct message",
			category: categories.StartApproval, channelID: "CHAN", approvers: []string{absent},
			slack:   &fakeChannelMembers{members: []string{"U_SOMEBODY"}},
			wantDMs: []string{absent}, wantDecisions: true, wantSlackAsked: true,
		},
		{
			name:     "Slack refuses for want of permission, directory lists the approver: no direct message, the refusal is logged",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present, absent},
			slack: &fakeChannelMembers{err: missingScope},
			directory: &fakeDirectory{members: map[string][]string{
				"slack_channel:CHAN#member": {syntheticCanonical(t, present)},
			}},
			wantDMs: []string{absent}, wantReview: true, wantSlackAsked: true,
			wantLogged: []string{"could not ask Slack who is in the channel", `"requestRef"="r1"`, `"channel"="CHAN"`, `"step"="slack"`, "missing_scope"},
		},
		{
			name:     "no Slack client, directory lists the approver: no direct message",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present},
			directory: &fakeDirectory{members: map[string][]string{
				"slack_channel:CHAN#member": {syntheticCanonical(t, present)},
			}},
			wantReview: true,
		},
		{
			name:     "Slack refuses and the directory has nothing recorded for the channel: every approver gets a direct message",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present, absent},
			slack:     &fakeChannelMembers{err: missingScope},
			directory: &fakeDirectory{},
			wantDMs:   []string{present, absent}, wantReview: true, wantSlackAsked: true,
		},
		{
			name:     "Slack and the directory both fail: every approver gets a direct message, both failures are logged, delivery succeeds",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present},
			slack:     &fakeChannelMembers{err: errors.New("slack is down")},
			directory: &fakeDirectory{err: errors.New("directory is down")},
			wantDMs:   []string{present}, wantReview: true, wantSlackAsked: true,
			wantLogged: []string{`"step"="slack"`, "slack is down", `"step"="directory"`, "directory is down"},
		},
		{
			name:     "no source at all: every approver gets a direct message",
			category: categories.ToolApproval, channelID: "CHAN", approvers: []string{present},
			wantDMs: []string{present}, wantReview: true,
		},
		{
			name:     "group direct message: nobody is asked about membership, every approver gets a direct message",
			category: categories.ToolApproval, channelID: "GROUPDM", approvers: []string{present},
			slack:   &fakeChannelMembers{members: []string{present}},
			wantDMs: []string{present}, wantReview: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged strings.Builder
			ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) {
				logged.WriteString(args)
				logged.WriteString("\n")
			}, funcr.Options{}))

			fc := &fakeSlackClient{}
			s := &interactionSender{client: fc, delivery: newInteractionDeliveryStore()}
			if tc.slack != nil {
				// A fingerprint of its own, so one case's remembered "may not
				// ask" never reaches another.
				s.members, s.membersFingerprint = tc.slack, t.Name()
			}
			if tc.directory != nil {
				s.deps.AuthzReader = tc.directory
			}

			_, err := s.Send(ctx, sessionWithChannel(tc.channelID, "1700000000.000001"),
				interactionEnvelope(t, channelevents.KindInteractionRequest, noteCarryingRequest(t, tc.category, tc.approvers...)))
			require.NoError(t, err, "Send")

			assert.Empty(t, fc.postEphemeralCalls, "a request offered from a note never posts a private in-channel prompt")
			assert.Equal(t, tc.wantDMs, fc.openConvCalls, "direct messages go to exactly the approvers not known to be in the channel")
			if tc.slack != nil {
				assert.Equal(t, tc.wantSlackAsked, len(tc.slack.calls) > 0, "conversations.members asked")
				assert.LessOrEqual(t, len(tc.slack.calls), 1, "membership is resolved once per request, not per approver")
			}
			for _, want := range tc.wantLogged {
				assert.Contains(t, logged.String(), want)
			}

			notes := publicPosts(t, fc, tc.channelID)
			require.Len(t, notes, 1, "exactly one public note")
			note := notes[0]
			assert.Contains(t, note, publicNoteCopy, "the note says what the publisher wrote for it")
			for _, private := range privateCardStrings {
				assert.NotContains(t, note, private, "the note carries none of the card's own text")
			}
			assert.NotContains(t, note, interactionDetailsActionID, "Show Details never appears on a public note")
			assert.Equal(t, tc.wantReview, strings.Contains(note, `"action_id":"`+noteReviewActionID+`"`), "Review button on the note")
			assert.Equal(t, tc.wantDecisions, strings.Contains(note, `"action_id":"approve"`), "Approve button on the note")
			assert.Equal(t, tc.wantDecisions, strings.Contains(note, `"action_id":"deny"`), "Deny button on the note")
			for _, id := range tc.approvers {
				assert.Contains(t, note, "<@"+id+">", "the note names every approver it is waiting on")
			}

			prompts, noteRef, ok := s.delivery.get("r1")
			require.True(t, ok, "delivery recorded")
			assert.Equal(t, tc.channelID, noteRef.ChannelID, "the note's ref is recorded for the resolution to edit")
			require.Len(t, prompts, len(tc.wantDMs), "one recorded card per direct message, none for approvers the note reaches")
			for i, id := range tc.wantDMs {
				assert.Equal(t, id, prompts[i].SlackUserID)
				assert.False(t, prompts[i].Ref.Ephemeral, "a direct message is editable by ref")
			}
		})
	}
}

// TestDirectMessageCarriesTheFullCard verifies an approver outside the
// conversation still gets everything privately: the card's own text, its
// decision buttons, and Show Details.
func TestDirectMessageCarriesTheFullCard(t *testing.T) {
	withRealCategories(t)
	fc := &fakeSlackClient{}
	s := &interactionSender{client: fc, delivery: newInteractionDeliveryStore()}

	_, err := s.Send(context.Background(), sessionWithChannel("CHAN", "1700000000.000001"),
		interactionEnvelope(t, channelevents.KindInteractionRequest, noteCarryingRequest(t, categories.ToolApproval, "U_ABSENT")))
	require.NoError(t, err, "Send")

	dms := publicPosts(t, fc, "DU_ABSENT")
	require.Len(t, dms, 1, "one direct message")
	for _, want := range []string{privateBody, privateField, privateExcerpt, `"action_id":"approve"`, `"action_id":"deny"`, interactionDetailsActionID} {
		assert.Contains(t, dms[0], want)
	}
}

// TestRequestWithoutPublicNoteKeepsItsDelivery verifies a request that posts
// no public note is delivered exactly as before: privately in the channel,
// with a direct message only as the fallback, and without asking anybody who
// is in the channel.
func TestRequestWithoutPublicNoteKeepsItsDelivery(t *testing.T) {
	withRealCategories(t)
	members := &fakeChannelMembers{members: []string{"U_APPROVER"}}
	fc := &fakeSlackClient{}
	s := &interactionSender{client: fc, delivery: newInteractionDeliveryStore(), members: members, membersFingerprint: t.Name()}

	_, err := s.Send(context.Background(), sessionWithChannel("CHAN", "1700000000.000001"),
		interactionEnvelope(t, channelevents.KindInteractionRequest, approvalRequestFor(categories.PreconditionWaiver, "U_APPROVER")))
	require.NoError(t, err, "Send")

	require.Len(t, fc.postEphemeralCalls, 1, "the private in-channel prompt is still how a note-less request is delivered")
	assert.False(t, fc.openedDM, "no direct message when the private prompt lands")
	assert.Empty(t, publicPosts(t, fc, "CHAN"), "no public note was asked for, so none is posted")
	assert.Empty(t, members.calls, "membership is only resolved for a request offered from a note")
}

// TestPresenceRemembersThatTheAppMayNotAsk verifies an app that was never
// granted the membership permission is not asked again on every approval: one
// refusal is remembered, and later requests go straight to the next source.
func TestPresenceRemembersThatTheAppMayNotAsk(t *testing.T) {
	members := &fakeChannelMembers{err: slackapi.SlackErrorResponse{Err: "missing_scope"}}
	s := &interactionSender{client: &fakeSlackClient{}, members: members, membersFingerprint: t.Name()}
	sess := sessionWithChannel("CHAN", "1700000000.000001")

	for range 3 {
		got := s.presenceFor(context.Background(), sess, "r1", logr.Discard())
		assert.Equal(t, presenceUnknown, got.source)
		assert.False(t, got.has("U_ANYBODY", identity.CanonicalUserID{}), "nobody is known to be present")
	}
	assert.Len(t, members.calls, 1, "Slack is asked once, then the refusal is remembered")
}

// TestExpiryTickerKeepsTheNotesButtons verifies the periodic re-render of a
// pending note sends its buttons again. Each tick replaces the whole message,
// so a tick without them would take the decision off a request still pending.
func TestExpiryTickerKeepsTheNotesButtons(t *testing.T) {
	withRealCategories(t)
	cases := []struct {
		name     string
		category string
		want     []string
	}{
		{name: "private card: Review survives a tick", category: categories.ToolApproval, want: []string{`"action_id":"` + noteReviewActionID + `"`}},
		{name: "public card: Approve and Deny survive a tick", category: categories.StartApproval, want: []string{`"action_id":"approve"`, `"action_id":"deny"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeSlackClient{}
			s := &interactionSender{client: fc}
			actions := notePromptActions(noteCarryingRequest(t, tc.category, "U_APPROVER"), "default/sess-1")
			require.NotEmpty(t, actions)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.runInteractionTicker(ctx, deliveryRef{ChannelID: "CHAN", TS: "2.2"}, time.Now(),
					time.Millisecond, publicNoteCopy, logr.Discard(), actions...)
			}()
			require.Eventually(t, func() bool { return len(fc.snapshotUpdateCalls()) > 0 },
				5*time.Second, time.Millisecond, "the ticker edits the note")
			cancel()
			<-done

			ticked := unescapedBlocksJSON(t, fc.snapshotUpdateCalls()[0].opts)
			for _, want := range tc.want {
				assert.Contains(t, ticked, want)
			}
			assert.Contains(t, ticked, publicNoteCopy, "and still says what the note said")
		})
	}
}

// TestRejectedClickRepliesPrivatelyAndLeavesTheMessage verifies a refused
// click — which may now be on the public note — is answered with a message
// only the clicker sees, and never by replacing the message that was clicked.
func TestRejectedClickRepliesPrivatelyAndLeavesTheMessage(t *testing.T) {
	bodies, srv := newResponseURLServer(t)
	defer srv.Close()
	fc := &fakeSlackClient{}
	s := &interactionSender{client: fc, httpClient: responseURLClient(srv), delivery: newInteractionDeliveryStore()}
	s.delivery.record("r1", nil, deliveryRef{ChannelID: "CHAN", TS: "2.2"})

	_, err := s.Send(context.Background(), channelkinds.SessionInfo{Namespace: "default", Name: "s1"},
		interactionEnvelope(t, channelevents.KindInteractionDecisionRejected, channelevents.InteractionDecisionRejectedPayload{
			RequestRef: "r1", Category: categories.StartApproval,
			Class: "not_authorized", Reason: "only a platform admin can decide this request",
			ResponseRef: testResponseURL,
		}))
	require.NoError(t, err, "Send")

	got := bodies.values()
	require.Len(t, got, 1, "one reply to the clicker")
	assert.Contains(t, got[0], `"replace_original":false`, "the clicked message is left as it is")
	assert.Contains(t, got[0], `"response_type":"ephemeral"`, "the reply is visible to the clicker only")
	assert.Contains(t, got[0], "only a platform admin can decide this request")
	assert.Empty(t, fc.updatedRefs, "a refused click edits nothing")
	_, _, ok := s.delivery.get("r1")
	assert.True(t, ok, "a refused click resolves nothing: the request is still pending")
}

// TestResolvedNoteOfAPrivateCardCarriesOnlyTheOutcome verifies what resolving a
// request leaves on its public note, by every route a resolution can take.
//
// For a category whose card is private the note becomes the verdict, who
// decided and the publisher's own note text — nothing the review step was
// hiding — while every copy sent by direct message keeps the full resolved
// card. For a category whose card is public the note keeps the full card. An
// unregistered category is treated as private.
func TestResolvedNoteOfAPrivateCardCarriesOnlyTheOutcome(t *testing.T) {
	const (
		present = "U_PRESENT"
		absent  = "U_ABSENT"
	)
	withRealCategories(t)

	// What only a recipient of the card may read once it is resolved.
	cardOnly := []string{privateBody, privateField, privateExcerpt}
	cases := []struct {
		name     string
		category string
		// clicker resolved the request by a click; empty is a timeout.
		clicker string
		// wantNoteCard says the note keeps the full resolved card.
		wantNoteCard bool
	}{
		{name: "private card, decided from the note or its review modal: note is trimmed, direct message keeps the card",
			category: categories.ToolApproval, clicker: present},
		{name: "private card, decided from a direct message: note is trimmed, direct message keeps the card",
			category: categories.ToolApproval, clicker: absent},
		{name: "private card, timed out: note is trimmed, direct message keeps the card",
			category: categories.ToolApproval},
		{name: "join request (private card), decided from the note: note is trimmed",
			category: categories.PermissionRequest, clicker: present},
		{name: "unregistered category, decided from the note: treated as private, note is trimmed",
			category: "category_nobody_registered", clicker: present},
		{name: "start request (public card), decided from the note: note keeps the full card",
			category: categories.StartApproval, clicker: present, wantNoteCard: true},
		{name: "start request (public card), timed out: note keeps the full card",
			category: categories.StartApproval, wantNoteCard: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bodies, srv := newResponseURLServer(t)
			defer srv.Close()
			fc := &fakeSlackClient{}
			s := &interactionSender{
				client: fc, httpClient: responseURLClient(srv), delivery: newInteractionDeliveryStore(),
				members: &fakeChannelMembers{members: []string{present}}, membersFingerprint: t.Name(),
			}
			sess := sessionWithChannel("CHAN", "1700000000.000001")
			request := noteCarryingRequest(t, tc.category, present, absent)
			_, err := s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionRequest, request))
			require.NoError(t, err, "send the request")
			require.Contains(t, fc.openConvCalls, absent, "precondition: the absent approver was sent the card")

			applied := channelevents.InteractionAppliedPayload{
				Category: tc.category, RequestRef: request.RequestRef, Outcome: channelevents.OutcomeExpired,
			}
			if tc.clicker != "" {
				applied.Outcome = channelevents.OutcomeApproved
				applied.DecidedBy = &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: identity.RawExternalID(tc.clicker)}
				applied.ResponseRef = testResponseURL
			}
			_, err = s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionApplied, applied))
			require.NoError(t, err, "resolve the request")

			var note, dm string
			for _, call := range fc.snapshotUpdateCalls() {
				rendered := unescapedBlocksJSON(t, call.opts)
				text := msgOptionText(t, call.channelID, call.opts)
				for _, private := range privateCardStrings {
					assert.NotContains(t, text, private, "the notification text of an edit carries nothing from the card")
				}
				switch call.channelID {
				case "CHAN":
					note = rendered
				case "DU_ABSENT":
					dm = rendered
				}
			}
			require.NotEmpty(t, note, "the note is edited")
			require.NotEmpty(t, dm, "the direct message is edited")

			// Whatever a click's response_url reached may have been the note.
			publicSurfaces := map[string]string{"the note": note}
			for _, body := range bodies.values() {
				var decoded any
				require.NoError(t, json.Unmarshal([]byte(body), &decoded), "response_url body is JSON")
				var plain bytes.Buffer
				enc := json.NewEncoder(&plain)
				enc.SetEscapeHTML(false)
				require.NoError(t, enc.Encode(decoded))
				publicSurfaces["the response_url edit"] = plain.String()
			}
			if tc.clicker != "" {
				require.Len(t, publicSurfaces, 2, "a click's response_url is edited too")
			}
			for where, rendered := range publicSurfaces {
				if tc.clicker != "" {
					assert.Contains(t, rendered, "Approved", "%s shows the verdict", where)
					assert.Contains(t, rendered, "<@"+tc.clicker+">", "%s names who decided", where)
				} else {
					assert.Contains(t, rendered, "Expired", "%s shows the verdict", where)
				}
				if !tc.wantNoteCard {
					assert.Contains(t, rendered, publicNoteCopy, "%s keeps the publisher's note text", where)
				}
				assert.NotContains(t, rendered, privateArgs, "%s never carries the details", where)
				assert.NotContains(t, rendered, `"action_id"`, "%s has no buttons left", where)
				for _, private := range cardOnly {
					if tc.wantNoteCard {
						assert.Contains(t, rendered, private, "%s keeps a public card in full", where)
					} else {
						assert.NotContains(t, rendered, private, "%s shows nothing the review step was hiding", where)
					}
				}
			}

			for _, private := range cardOnly {
				assert.Contains(t, dm, private, "a copy sent by direct message keeps the full resolved card")
			}
		})
	}
}

// TestInitiatorNoticeIsPublicFormUnlessTheCardWasTheirs verifies the fallback
// notice a session's initiator gets when nothing else could be settled: they
// see the full resolved card only if the card had been sent to them, and the
// public form otherwise.
func TestInitiatorNoticeIsPublicFormUnlessTheCardWasTheirs(t *testing.T) {
	withRealCategories(t)
	const email, initiatorID = "initiator@example.com", "U_INITIATOR"
	cases := []struct {
		name      string
		recipient string
		wantCard  bool
	}{
		{name: "card was sent to somebody else: the initiator gets the verdict only", recipient: "U_APPROVER"},
		{name: "card was sent to the initiator: they get the full resolved card", recipient: initiatorID, wantCard: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := fakeClientWithUser(email, initiatorID)
			s := &interactionSender{client: fc, delivery: newInteractionDeliveryStore()}
			request := noteCarryingRequest(t, categories.PreconditionWaiver, tc.recipient)
			request.Audience.PublicNote, request.Audience.PublicNoteBody = false, ""
			// Recorded as a private in-channel prompt nobody clicked: nothing
			// can be edited, so the resolution falls back to the notice.
			s.delivery.record(request.RequestRef, []promptDelivery{{
				SlackUserID: tc.recipient, Ref: deliveryRef{ChannelID: "CHAN", TS: "1.1", Ephemeral: true},
			}}, deliveryRef{})
			s.delivery.recordRequest(request.RequestRef, request)

			sess := sessionWithChannel("CHAN", "1700000000.000001")
			sess.SessionInitiator = identity.CanonicalFromTrusted(emailCanonical(email), "test fixture")
			_, err := s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionApplied,
				channelevents.InteractionAppliedPayload{
					Category: request.Category, RequestRef: request.RequestRef, Outcome: channelevents.OutcomeExpired,
				}))
			require.NoError(t, err, "Send")

			calls := fc.snapshotEphemeralCalls()
			require.Len(t, calls, 1, "the initiator is sent one notice")
			assert.Equal(t, initiatorID, calls[0].userID)
			notice := unescapedBlocksJSON(t, calls[0].options)
			assert.Contains(t, notice, "Expired")
			for _, private := range []string{privateBody, privateField, privateExcerpt} {
				assert.Equal(t, tc.wantCard, strings.Contains(notice, private))
			}
		})
	}
}

// TestInChannelApproverIsAlsoMessagedOnlyWhenTheNoteCouldStrandThem verifies
// which approvers the note reaches are sent the card directly as well. The
// note alone can strand an approver only when it offers Review (the card is
// private) AND no durable copy of the request is kept, since Review then has
// nothing to open after a restart. A direct copy is settled like any other.
func TestInChannelApproverIsAlsoMessagedOnlyWhenTheNoteCouldStrandThem(t *testing.T) {
	const approver = "U_PRESENT"
	withRealCategories(t)
	cases := []struct {
		name     string
		category string
		wantDM   bool
	}{
		{name: "join request (private card, no durable copy): note plus a direct message, and nobody is asked who is in the channel",
			category: categories.PermissionRequest, wantDM: true},
		{name: "tool approval (private card, durable copy kept): note only, membership asked once", category: categories.ToolApproval},
		{name: "start request (public card): note only, membership asked once", category: categories.StartApproval},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeSlackClient{}
			members := &fakeChannelMembers{members: []string{approver}}
			directory := &fakeDirectory{}
			s := &interactionSender{
				client: fc, delivery: newInteractionDeliveryStore(),
				members: members, membersFingerprint: t.Name(),
				deps: channelkinds.Deps{AuthzReader: directory},
			}
			sess := sessionWithChannel("CHAN", "1700000000.000001")
			request := noteCarryingRequest(t, tc.category, approver)
			_, err := s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionRequest, request))
			require.NoError(t, err, "Send")

			require.Len(t, publicPosts(t, fc, "CHAN"), 1, "the note is posted either way")
			assert.Empty(t, fc.postEphemeralCalls, "never a private in-channel prompt")
			assert.Equal(t, tc.wantDM, fc.openedDM, "direct message to an approver the note reaches")
			if tc.wantDM {
				// Every approver is messaged directly, so who is in the
				// channel would change nothing: neither source is asked.
				assert.Empty(t, members.calls, "Slack is not asked for an answer that would be discarded")
				assert.Empty(t, directory.calls, "nor is the directory")
			} else {
				assert.Len(t, members.calls, 1, "Slack is asked once when the answer decides who is messaged")
			}
			prompts, _, ok := s.delivery.get(request.RequestRef)
			require.True(t, ok)
			if !tc.wantDM {
				assert.Empty(t, prompts)
				return
			}
			require.Len(t, prompts, 1, "the direct copy is recorded")
			assert.Equal(t, approver, prompts[0].SlackUserID)

			// Resolution settles the direct copy with everything else.
			_, err = s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionApplied,
				channelevents.InteractionAppliedPayload{Category: tc.category, RequestRef: request.RequestRef, Outcome: channelevents.OutcomeExpired}))
			require.NoError(t, err, "resolve")
			assert.Contains(t, fc.updatedRefs, prompts[0].Ref.ChannelID+":"+prompts[0].Ref.TS, "the direct copy is edited to the outcome")
		})
	}
}

// TestJoinRequestIsDecidableFromItsDirectMessageAfterARestart follows the case
// the direct copy exists for. An owner in the conversation is sent the join
// request directly; the process then loses everything it remembered. The
// button on that message still publishes the owner's decision, and the
// outcome that comes back is still rendered — through the click's
// response_url, the one handle that did not depend on the lost record.
// (That the decision pipe decides a join request with no stored copy of it is
// covered beside the pipe: TestHandleInteractionDecision_NoDurablePromptRecord_StillDecides.)
func TestJoinRequestIsDecidableFromItsDirectMessageAfterARestart(t *testing.T) {
	const owner = "U_OWNER"
	withRealCategories(t)
	sess := sessionWithChannel("CHAN", "1700000000.000001")
	request := noteCarryingRequest(t, categories.PermissionRequest, owner)

	// Before the restart: the owner, who is in the conversation, gets the card directly.
	before := &fakeSlackClient{}
	sender := &interactionSender{
		client: before, delivery: newInteractionDeliveryStore(),
		members: &fakeChannelMembers{members: []string{owner}}, membersFingerprint: t.Name(),
	}
	_, err := sender.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionRequest, request))
	require.NoError(t, err, "send the request")
	dms := publicPosts(t, before, "D"+owner)
	require.Len(t, dms, 1, "the owner has the card in a direct message")
	require.Contains(t, dms[0], `"action_id":"approve"`, "with the decision on it")

	// After the restart: a listener and a sender that remember nothing.
	l, _, _ := newReviewListener(t, nil)
	pub := &recordingNATSPub{}
	l.deps.NATSPublish = pub.Publish
	handled, err := l.handleInteractionDecisionClick(context.Background(), slackapi.InteractionCallback{
		Type:        slackapi.InteractionTypeBlockActions,
		ResponseURL: testResponseURL,
		User:        slackapi.User{ID: owner},
		ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{
			ActionID: "approve",
			Value:    encodeInteractionButtonValue(request.RequestRef, "approve", request.Category, "default/sess-1"),
		}}},
	})
	require.NoError(t, err)
	require.True(t, handled)
	require.Len(t, pub.published, 1, "the click on the direct message is published as a decision")
	var env channelevents.Envelope
	require.NoError(t, json.Unmarshal(pub.published[0].body, &env))
	var decision channelevents.InteractionDecisionPayload
	require.NoError(t, json.Unmarshal(env.Payload, &decision))
	assert.Equal(t, identity.RawExternalID(owner), decision.Decider.ExternalID)
	assert.Equal(t, request.RequestRef, decision.RequestRef)

	bodies, srv := newResponseURLServer(t)
	defer srv.Close()
	after := &fakeSlackClient{}
	restarted := &interactionSender{client: after, httpClient: responseURLClient(srv), delivery: newInteractionDeliveryStore()}
	_, err = restarted.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionApplied,
		channelevents.InteractionAppliedPayload{
			Category: decision.Category, RequestRef: decision.RequestRef, Outcome: channelevents.OutcomeApproved,
			DecidedBy: &decision.Decider, ResponseRef: decision.ResponseRef,
		}))
	require.NoError(t, err, "render the outcome with nothing remembered")

	replies := bodies.values()
	require.Len(t, replies, 1, "the clicked message is edited through its response_url")
	assert.Contains(t, replies[0], `"replace_original":true`)
	assert.Contains(t, replies[0], "Approved")
	assert.Empty(t, after.postEphemeralCalls, "and nobody needs a fallback notice")
}

// TestReshownRequestOffersInterruptPrivately verifies where the "Interrupt &
// Send Now" button of a request that is shown again goes: never on the public
// note, on the direct message of an approver who gets one, and in a private
// in-channel message — a line of context and the button, nothing of the card —
// for an approver the note reaches.
func TestReshownRequestOffersInterruptPrivately(t *testing.T) {
	const (
		present = "U_PRESENT"
		absent  = "U_ABSENT"
	)
	withRealCategories(t)
	interrupt := `"action_id":"` + interactionResurfaceInterruptActionID + `"`

	fc := &fakeSlackClient{}
	s := &interactionSender{
		client: fc, delivery: newInteractionDeliveryStore(),
		members: &fakeChannelMembers{members: []string{present}}, membersFingerprint: t.Name(),
	}
	request := noteCarryingRequest(t, categories.ToolApproval, present, absent)
	env := interactionEnvelope(t, channelevents.KindInteractionRequest, request)
	env.ResurfaceInterruptRequestID = "interrupt-1"
	_, err := s.Send(context.Background(), sessionWithChannel("CHAN", "1700000000.000001"), env)
	require.NoError(t, err, "Send")

	notes := publicPosts(t, fc, "CHAN")
	require.Len(t, notes, 1)
	assert.NotContains(t, notes[0], interrupt, "the public note never carries the interrupt button")
	assert.Contains(t, notes[0], `"action_id":"`+noteReviewActionID+`"`, "it still offers Review")

	dms := publicPosts(t, fc, "D"+absent)
	require.Len(t, dms, 1, "the approver outside the conversation gets the card directly")
	assert.Contains(t, dms[0], interrupt, "and the interrupt button rides it, as before")

	ephemerals := fc.snapshotEphemeralCalls()
	require.Len(t, ephemerals, 1, "one private in-channel message, for the approver the note reaches")
	assert.Equal(t, "CHAN", ephemerals[0].channelID)
	assert.Equal(t, present, ephemerals[0].userID)
	private := unescapedBlocksJSON(t, ephemerals[0].options)
	assert.Contains(t, private, interrupt, "it carries the interrupt button")
	for _, notWanted := range append([]string{`"action_id":"approve"`, `"action_id":"deny"`, noteReviewActionID, interactionDetailsActionID}, privateCardStrings...) {
		assert.NotContains(t, private, notWanted, "and nothing of the card or its decision")
	}

	// Pressing it is an ordinary decision under the queued-messages category,
	// so the decision pipe's participant check still decides who may.
	var value string
	for _, b := range appendInteractionResurfaceInterrupt(nil, env, "default/sess-1") {
		for _, el := range b.(*slackapi.ActionBlock).Elements.ElementSet {
			value = el.(*slackapi.ButtonBlockElement).Value
		}
	}
	l, _, _ := newReviewListener(t, nil)
	pub := &recordingNATSPub{}
	l.deps.NATSPublish = pub.Publish
	handled, err := l.handleInteractionDecisionClick(context.Background(), slackapi.InteractionCallback{
		Type: slackapi.InteractionTypeBlockActions, ResponseURL: testResponseURL, User: slackapi.User{ID: present},
		ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{
			{ActionID: interactionResurfaceInterruptActionID, Value: value},
		}},
	})
	require.NoError(t, err)
	require.True(t, handled)
	require.Len(t, pub.published, 1)
	var published channelevents.Envelope
	require.NoError(t, json.Unmarshal(pub.published[0].body, &published))
	require.Equal(t, channelevents.KindInteractionDecision, published.Kind)
	var decision channelevents.InteractionDecisionPayload
	require.NoError(t, json.Unmarshal(published.Payload, &decision))
	assert.Equal(t, categories.QueuedMessages, decision.Category, "a participant-policy category, checked at click time")
	assert.Equal(t, "interrupt-1", decision.RequestRef)
	assert.Equal(t, identity.RawExternalID(present), decision.Decider.ExternalID)
}

// TestFirstShowingOffersNoInterrupt verifies a request that is not being
// shown again sends nobody a private in-channel message.
func TestFirstShowingOffersNoInterrupt(t *testing.T) {
	withRealCategories(t)
	fc := &fakeSlackClient{}
	s := &interactionSender{
		client: fc, delivery: newInteractionDeliveryStore(),
		members: &fakeChannelMembers{members: []string{"U_PRESENT"}}, membersFingerprint: t.Name(),
	}
	_, err := s.Send(context.Background(), sessionWithChannel("CHAN", "1700000000.000001"),
		interactionEnvelope(t, channelevents.KindInteractionRequest, noteCarryingRequest(t, categories.ToolApproval, "U_PRESENT")))
	require.NoError(t, err)
	assert.Empty(t, fc.postEphemeralCalls)
}

// TestReshownRequestSupersedesItsEarlierNote verifies a request shown again
// leaves exactly one note with live controls: the new note carries them, and
// each earlier note is edited to a fixed line saying it was superseded, with
// no button and none of the request's text. Resolution then edits the live
// note and leaves the superseded ones as they are — unless superseding one
// had failed, in which case it is settled then, so nothing stays "pending".
func TestReshownRequestSupersedesItsEarlierNote(t *testing.T) {
	const approver = "U_PRESENT"
	withRealCategories(t)
	cases := []struct {
		name string
		// shows is how many times the request is delivered.
		shows int
		// retireErrs are returned by successive attempts to supersede a note.
		retireErrs []error
		// wantSuperseded are the notes edited to the superseded line, in order.
		wantSuperseded []string
		// wantResolved are the notes edited to the outcome on resolution.
		wantResolved []string
	}{
		{name: "shown once: nothing is superseded, the note is resolved",
			shows: 1, wantResolved: []string{"CHAN:10.1"}},
		{name: "shown twice: the first note is superseded, only the second is resolved",
			shows: 2, wantSuperseded: []string{"CHAN:10.1"}, wantResolved: []string{"CHAN:10.2"}},
		{name: "shown three times: the first and second are superseded in turn, only the third is resolved",
			shows: 3, wantSuperseded: []string{"CHAN:10.1", "CHAN:10.2"}, wantResolved: []string{"CHAN:10.3"}},
		{name: "shown twice, superseding the first fails: the live note and the first are both resolved",
			shows: 2, retireErrs: []error{errors.New("boom")},
			wantSuperseded: []string{"CHAN:10.1"}, wantResolved: []string{"CHAN:10.2", "CHAN:10.1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeSlackClient{postedTSs: []string{"10.1", "10.2", "10.3"}, updateErrs: tc.retireErrs}
			s := &interactionSender{
				client: fc, delivery: newInteractionDeliveryStore(),
				members: &fakeChannelMembers{members: []string{approver}}, membersFingerprint: t.Name(),
			}
			sess := sessionWithChannel("CHAN", "1700000000.000001")
			request := noteCarryingRequest(t, categories.ToolApproval, approver)
			for range tc.shows {
				_, err := s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionRequest, request))
				require.NoError(t, err, "show the request")
			}

			notes := publicPosts(t, fc, "CHAN")
			require.Len(t, notes, tc.shows, "each showing posts a note")
			for _, note := range notes {
				assert.Contains(t, note, `"action_id":"`+noteReviewActionID+`"`, "a note is posted with its controls")
			}

			retired := fc.snapshotUpdateCalls()
			require.Len(t, retired, len(tc.wantSuperseded), "one edit per earlier note")
			for i, call := range retired {
				assert.Equal(t, tc.wantSuperseded[i], call.channelID+":"+call.ts)
				rendered := unescapedBlocksJSON(t, call.opts)
				assert.Contains(t, rendered, "posted again later", "it says it was superseded")
				assert.NotContains(t, rendered, `"action_id"`, "and carries no button")
				assert.NotContains(t, rendered, publicNoteCopy, "nor the request's note text")
				for _, private := range privateCardStrings {
					assert.NotContains(t, rendered, private)
				}
			}
			_, live, ok := s.delivery.get(request.RequestRef)
			require.True(t, ok)
			assert.Equal(t, tc.wantResolved[0], live.ChannelID+":"+live.TS, "the newest note is the live one")

			_, err := s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionApplied,
				channelevents.InteractionAppliedPayload{Category: request.Category, RequestRef: request.RequestRef, Outcome: channelevents.OutcomeExpired}))
			require.NoError(t, err, "resolve")

			var resolved []string
			for _, call := range fc.snapshotUpdateCalls()[len(retired):] {
				resolved = append(resolved, call.channelID+":"+call.ts)
				assert.Contains(t, unescapedBlocksJSON(t, call.opts), "Expired")
			}
			assert.ElementsMatch(t, tc.wantResolved, resolved,
				"resolution edits the live note, and an earlier one only if it could not be superseded")
			assert.Empty(t, s.delivery.earlierNotes(request.RequestRef), "the record is dropped with everything it remembered")
		})
	}
}

// blockingUpdateClient is a Slack client whose chat.update blocks until it is
// released, and ignores cancellation meanwhile — an update Slack has already
// accepted and is still applying.
type blockingUpdateClient struct {
	*fakeSlackClient
	entered chan struct{}
	release chan struct{}
}

func (c *blockingUpdateClient) UpdateMessageContext(ctx context.Context, channelID, ts string, opts ...slackapi.MsgOption) (string, string, string, error) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.release
	return c.fakeSlackClient.UpdateMessageContext(ctx, channelID, ts, opts...)
}

// TestStoppingTheTickerWaitsForATickInFlight verifies retiring a note cannot
// lose a race with that note's own ticker. A tick already inside its
// chat.update when the ticker is cancelled would land after the retiring edit
// and put "pending" back, so stopping must not return until that update has
// finished — and must still return, reporting failure, if it never does.
func TestStoppingTheTickerWaitsForATickInFlight(t *testing.T) {
	fc := &blockingUpdateClient{fakeSlackClient: &fakeSlackClient{}, entered: make(chan struct{}, 1), release: make(chan struct{})}
	s := &interactionSender{client: fc}

	// A ticker whose first tick is immediate, registered as launchExpiryTicker
	// registers one.
	tickCtx, cancel := context.WithCancel(context.Background())
	h := &tickerHandle{cancel: cancel, done: make(chan struct{})}
	s.tickCancel = map[string]*tickerHandle{"r1": h}
	go func() {
		defer close(h.done)
		s.runInteractionTicker(tickCtx, deliveryRef{ChannelID: "CHAN", TS: "2.2"}, time.Now(), time.Millisecond, publicNoteCopy, logr.Discard())
	}()
	select {
	case <-fc.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the ticker never started an update")
	}

	stopped := make(chan bool, 1)
	go func() { stopped <- s.stopExpiryTicker("r1", logr.Discard()) }()
	select {
	case <-stopped:
		t.Fatal("stopExpiryTicker returned while a tick was still inside its update")
	case <-time.After(100 * time.Millisecond):
	}

	close(fc.release)
	select {
	case ok := <-stopped:
		assert.True(t, ok, "once the in-flight update finishes the ticker is known to have stopped")
	case <-time.After(5 * time.Second):
		t.Fatal("stopExpiryTicker did not return after the in-flight update finished")
	}
	landed := len(fc.snapshotUpdateCalls())
	assert.Equal(t, 1, landed, "only the tick that was in flight landed")
	time.Sleep(20 * time.Millisecond)
	assert.Len(t, fc.snapshotUpdateCalls(), landed, "and none lands after the ticker is reported stopped")
	assert.True(t, s.stopExpiryTicker("r1", logr.Discard()), "stopping a ticker that is not running is a no-op")
}
