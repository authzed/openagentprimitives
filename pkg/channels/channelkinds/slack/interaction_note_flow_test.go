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
			name:     "join request (private card), owner in the channel: note carries only Review, no direct message",
			category: categories.PermissionRequest, channelID: "CHAN", approvers: []string{present},
			slack:      &fakeChannelMembers{members: []string{present}},
			wantReview: true, wantSlackAsked: true,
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
			require.Equal(t, []string{absent}, fc.openConvCalls, "precondition: only the absent approver was sent the card")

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
