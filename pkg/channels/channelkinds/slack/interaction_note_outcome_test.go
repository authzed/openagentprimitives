package slack

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// noteOfCategory is a note-carrying request whose note is shaped as each
// category's real publisher shapes it.
func noteOfCategory(t *testing.T, category string, approver string) channelevents.InteractionRequestPayload {
	t.Helper()
	p := noteCarryingRequest(t, category, approver)
	switch category {
	case categories.PermissionRequest:
		p.Audience.PublicNoteBody = "Note: 1 file on this message won't carry through once approved — please re-send after approval."
		p.Audience.PublicNoteRequester = &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: "U_SAM"}
		p.Audience.PublicNoteAction = "join this session"
	case categories.StartApproval:
		p.Audience.PublicNoteBody = ""
		p.Audience.PublicNoteRequester = &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: "U_GUEST"}
		p.Audience.PublicNoteAction = "start a session here"
	default: // tool_approval: a neutral free-text sentence, no structured request
		p.Audience.PublicNoteBody = "*Approval Lab* wants to Read the contents of vault note payroll-q3."
	}
	return p
}

// pendingWords say a request is still open. None may survive on a resolved
// note.
var pendingWords = []string{"pending", "awaiting", "Approval needed", "asked to", "once approved", "re-send after approval", "Waiting on"}

// TestResolvedNoteSaysWhatBecameOfTheRequest verifies a resolved note never
// still reads as pending, for every category that posts one and every way a
// request ends. A request its publisher described as a fact (who asked, what
// for) is restated as the outcome — "<requester>'s request to join this
// session was approved." — and a free-text note that already reads neutrally
// stays as it is under the verdict. The verdict and who decided are always
// there; the pending note still says it is pending.
func TestResolvedNoteSaysWhatBecameOfTheRequest(t *testing.T) {
	const (
		approver = "U_PRESENT"
		outsider = "U_ABSENT"
	)
	withRealCategories(t)
	outcomes := []struct {
		route   string
		outcome string
		verdict string
		// clicker resolved it by a click; empty is a timeout, naming nobody.
		clicker string
	}{
		{route: "approved from the note", outcome: channelevents.OutcomeApproved, verdict: "Approved", clicker: approver},
		{route: "approved from a direct message", outcome: channelevents.OutcomeApproved, verdict: "Approved", clicker: outsider},
		{route: "denied from the note", outcome: channelevents.OutcomeDenied, verdict: "Denied", clicker: approver},
		{route: "denied from a direct message", outcome: channelevents.OutcomeDenied, verdict: "Denied", clicker: outsider},
		{route: "timed out", outcome: channelevents.OutcomeExpired, verdict: "Expired"},
	}
	cases := []struct {
		category string
		// wantLine is the request line expected on the resolved note, per outcome.
		wantLine map[string]string
		// wantPending is the request line on the pending note.
		wantPending string
	}{
		{
			category:    categories.PermissionRequest,
			wantPending: "<@U_SAM> asked to join this session.",
			wantLine: map[string]string{
				channelevents.OutcomeApproved: "✅ <@U_SAM>'s request to join this session was approved.",
				channelevents.OutcomeDenied:   "<@U_SAM>'s request to join this session was declined.",
				channelevents.OutcomeExpired:  "<@U_SAM>'s request to join this session expired before anyone decided.",
			},
		},
		{
			category:    categories.StartApproval,
			wantPending: "<@U_GUEST> asked to start a session here.",
			wantLine: map[string]string{
				channelevents.OutcomeApproved: "✅ <@U_GUEST>'s request to start a session here was approved.",
				channelevents.OutcomeDenied:   "<@U_GUEST>'s request to start a session here was declined.",
				channelevents.OutcomeExpired:  "<@U_GUEST>'s request to start a session here expired before anyone decided.",
			},
		},
		{
			category:    categories.ToolApproval,
			wantPending: "*Approval Lab* wants to Read the contents of vault note payroll-q3.",
			wantLine: map[string]string{
				channelevents.OutcomeApproved: "*Approval Lab* wants to Read the contents of vault note payroll-q3.",
				channelevents.OutcomeDenied:   "*Approval Lab* wants to Read the contents of vault note payroll-q3.",
				channelevents.OutcomeExpired:  "*Approval Lab* wants to Read the contents of vault note payroll-q3.",
			},
		},
	}
	for _, tc := range cases {
		for _, o := range outcomes {
			t.Run(tc.category+", "+o.route+": the note says what happened, not that it is pending", func(t *testing.T) {
				bodies, srv := newResponseURLServer(t)
				defer srv.Close()
				fc := &fakeSlackClient{}
				s := &interactionSender{
					client: fc, httpClient: responseURLClient(srv), delivery: newInteractionDeliveryStore(),
					members: &fakeChannelMembers{members: []string{approver}}, membersFingerprint: t.Name(),
				}
				sess := sessionWithChannel("CHAN", "1700000000.000001")
				request := noteOfCategory(t, tc.category, approver)
				request.Audience.Approvers = approvalRequestFor(tc.category, approver, outsider).Audience.Approvers
				_, err := s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionRequest, request))
				require.NoError(t, err, "send")

				notes := publicPosts(t, fc, "CHAN")
				require.Len(t, notes, 1)
				assert.Contains(t, notes[0], "Approval pending", "the pending note says it is pending")
				assert.Contains(t, notes[0], tc.wantPending, "and describes the request")

				applied := channelevents.InteractionAppliedPayload{Category: tc.category, RequestRef: request.RequestRef, Outcome: o.outcome}
				if o.clicker != "" {
					applied.DecidedBy = &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: identity.RawExternalID(o.clicker)}
					applied.ResponseRef = testResponseURL
				}
				_, err = s.Send(context.Background(), sess, interactionEnvelope(t, channelevents.KindInteractionApplied, applied))
				require.NoError(t, err, "resolve")

				var note string
				for _, call := range fc.snapshotUpdateCalls() {
					if call.channelID == "CHAN" {
						note = unescapedBlocksJSON(t, call.opts)
					}
				}
				require.NotEmpty(t, note, "the note is edited")
				surfaces := map[string]string{"the note": note}
				for _, b := range bodies.values() {
					var decoded any
					require.NoError(t, json.Unmarshal([]byte(b), &decoded))
					surfaces["the clicked message"] = unescapedJSON(t, decoded)
				}
				for where, rendered := range surfaces {
					assert.Contains(t, rendered, o.verdict, "%s shows the verdict", where)
					if o.clicker != "" {
						assert.Contains(t, rendered, "by <@"+o.clicker+">", "%s says who decided", where)
					}
					assert.Contains(t, rendered, tc.wantLine[o.outcome], "%s restates the request", where)
					for _, w := range pendingWords {
						if tc.category == categories.ToolApproval && w == "asked to" {
							continue
						}
						assert.False(t, strings.Contains(rendered, w), "%s must not say %q once resolved", where, w)
					}
				}
			})
		}
	}
}

// unescapedJSON re-encodes v without Go's HTML escaping, so "<@U…>" reads as
// Slack receives it.
func unescapedJSON(t *testing.T, v any) string {
	t.Helper()
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(v))
	return b.String()
}
