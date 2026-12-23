package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// requestedByToolApproval is a tool_approval prompt shaped the way the runner
// publishes it (host_approval.go toolApprovalFields): an optional leading
// "Requested by" row carrying the requester as a structured identity in
// Mentions, with Value as the plain fallback, followed by the card's usual
// rows. nil requester means the runner knew nobody and sent no row. publicNote
// says whether the request is offered from a public note in the thread, as the
// runner's tool_approval is.
func requestedByToolApproval(requester *channelevents.InteractionField, publicNote bool) channelevents.InteractionRequestPayload {
	var fields []channelevents.InteractionField
	if requester != nil {
		fields = append(fields, *requester)
	}
	fields = append(fields,
		channelevents.InteractionField{Label: "Why", Value: "need to land the fix"},
		channelevents.InteractionField{Label: "Permission", Value: "push to the repository"},
	)
	p := channelevents.InteractionRequestPayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: "default", Name: "sess-1"},
		Category:        "tool_approval",
		RequestRef:      "req-requested-by",
		Lead:            "Approval needed",
		Body:            requestedByNoteBody,
		Fields:          fields,
		Actions: []channelevents.InteractionAction{
			{ID: "approve", Label: "Approve", Style: channelevents.ActionStylePrimary, Kind: channelevents.ActionKindDecision},
			{ID: "deny", Label: "Deny", Style: channelevents.ActionStyleDanger, Kind: channelevents.ActionKindDecision},
		},
		Audience: channelevents.InteractionAudience{
			Scope:     channelevents.AudienceApprovers,
			Approvers: []channelevents.ExternalIdentity{{Kind: identity.KindSlack, ExternalID: "U_APPROVER"}},
		},
	}
	if publicNote {
		p.Audience.PublicNote = true
		p.Audience.PublicNoteBody = requestedByNoteBody
	}
	return p
}

// requestedByNoteBody is the public note's sentence, the same shape the runner
// writes for a tool approval ("<agent> wants to <what>"): it names no person.
const requestedByNoteBody = "demo-agent wants to push the fix branch."

// The tool-approval card names who is asking on every PRIVATE surface an
// approver reads it on, pending and resolved, and on none of the public ones.
//
// Offered from a public note (the runner's tool_approval): the note names
// only the approvers it waits on; the requester is on the direct message sent
// to an approver outside the conversation, on the Review modal an approver in
// it opens, and on the direct message once it is resolved — never on the note,
// before or after, nor on the click's response_url edit, which may have been
// the note.
//
// Without a public note: on the private in-channel card and on the card it
// becomes once decided. The second is not automatic — the resolved card is
// rebuilt from the cached request and swept inert (escapePublisherPayload), so
// a mention composed for the pending card could come back as a literal
// "&lt;@U_ALICE&gt;", or vanish.
//
// Driven through the sender end to end, because the halves live in different
// functions: sendRequest resolves the mention and writes the cache, the Review
// modal and sendDecisionApplied read it back and rebuild.
func TestInteractionSender_ToolApproval_NamesTheRequesterOnPendingAndResolvedCards(t *testing.T) {
	withRealCategories(t)
	cases := []struct {
		name      string
		requester *channelevents.InteractionField
		// lookups seeds users.lookupByEmail (email → Slack id).
		lookups map[string]string
		// want is the rendered row; "" means the card must carry no row at all.
		want string
		// notWant is what must never appear on any card.
		notWant string
		// display is how the requester could be named; none of it may reach
		// a public surface.
		display []string
		// wantLookups is how many users.lookupByEmail calls resolving the
		// cards may cost (the approver here is addressed by raw id, so any
		// lookup is the requester's).
		wantLookups int
	}{
		// The two shapes the runner emits for the current speaker
		// (speakerRequesterIdentity): the turn Author's own canonical as a
		// Subject passthrough.
		{
			name: "current speaker with a verified email: resolved by address to a live mention",
			requester: &channelevents.InteractionField{
				Label: "Requested by", Value: "bob@corp.example",
				Mentions: []channelevents.ExternalIdentity{{
					Kind: identity.KindSlack, Email: "bob@corp.example",
					Subject: identity.Subject("user:" + emailCanonical("bob@corp.example")),
				}},
			},
			lookups:     map[string]string{"bob@corp.example": "U_BOB"},
			want:        "*Requested by*: <@U_BOB>",
			notWant:     "&lt;@U_BOB&gt;",
			display:     []string{"U_BOB", "bob@corp.example"},
			wantLookups: 1,
		},
		{
			name: "current speaker with no email (synthetic slack canonical): a live mention, no API call",
			requester: &channelevents.InteractionField{
				Label: "Requested by", Value: "U_BOB",
				Mentions: []channelevents.ExternalIdentity{{
					Kind: identity.KindSlack, ExternalID: "U_BOB",
					// emailCanonical is just base64url, which is also how a
					// synthetic kind:teamScope:externalID canonical is encoded.
					Subject: identity.Subject("user:" + emailCanonical("slack:T1:U_BOB")),
				}},
			},
			want:    "*Requested by*: <@U_BOB>",
			notWant: "&lt;@U_BOB&gt;",
			display: []string{"U_BOB"},
		},
		{
			name: "slack requester: a live <@U…> mention on the pending and the approved card",
			requester: &channelevents.InteractionField{
				Label: "Requested by", Value: "U_ALICE",
				Mentions: []channelevents.ExternalIdentity{{Kind: identity.KindSlack, ExternalID: "U_ALICE"}},
			},
			want:    "*Requested by*: <@U_ALICE>",
			notWant: "&lt;@U_ALICE&gt;",
			display: []string{"U_ALICE"},
		},
		{
			name: "idp requester (app-tool widget viewer): the plain email, never a mention",
			requester: &channelevents.InteractionField{
				Label: "Requested by", Value: "viewer@corp.example",
				Mentions: []channelevents.ExternalIdentity{{
					Kind: identity.KindIdP, Email: "viewer@corp.example", ExternalID: "viewer@corp.example",
				}},
			},
			want:    "*Requested by*: viewer@corp.example",
			notWant: "*Requested by*: <@",
			display: []string{"viewer@corp.example"},
		},
		{
			name:    "no requester: no Requested by line on any card",
			notWant: "Requested by",
		},
	}
	applied := func(responseRef string) channelevents.InteractionAppliedPayload {
		return channelevents.InteractionAppliedPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: "default", Name: "sess-1"},
			Category:        "tool_approval",
			RequestRef:      "req-requested-by",
			Outcome:         channelevents.OutcomeApproved,
			DecidedBy:       &channelevents.ExternalIdentity{Kind: identity.KindSlack, ExternalID: "U_APPROVER"},
			ResponseRef:     responseRef,
		}
	}
	newSender := func(t *testing.T, tc int, srv *http.Client) (*interactionSender, *fakeSlackClient) {
		t.Helper()
		c := &fakeSlackClient{lookupByEmail: map[string]*slackapi.User{}}
		for email, id := range cases[tc].lookups {
			c.lookupByEmail[email] = &slackapi.User{ID: id, Profile: slackapi.UserProfile{Email: email}}
		}
		return &interactionSender{client: c, httpClient: srv, delivery: newInteractionDeliveryStore()}, c
	}
	checkPrivate := func(t *testing.T, want, notWant, surface, text string) {
		t.Helper()
		if want != "" {
			assert.Contains(t, text, want, "%s must name the requester", surface)
		}
		assert.NotContains(t, text, notWant, "%s", surface)
	}
	checkPublic := func(t *testing.T, display []string, surface, text string) {
		t.Helper()
		assert.NotContains(t, text, "Requested by", "%s must not carry the requester row", surface)
		for _, d := range display {
			assert.NotContains(t, text, d, "%s must not name the requester", surface)
		}
	}

	for i, tc := range cases {
		t.Run("offered from the public note: "+tc.name, func(t *testing.T) {
			bodies, srv := newResponseURLServer(t)
			defer srv.Close()
			s, c := newSender(t, i, responseURLClient(srv))
			sess := sessionWithChannel("C01CHAN", "1700000000.000100")

			_, err := s.Send(context.Background(), sess,
				interactionEnvelope(t, channelevents.KindInteractionRequest, requestedByToolApproval(tc.requester, true)))
			require.NoError(t, err, "Send request")
			assert.Empty(t, c.postEphemeralCalls, "a request offered from a note posts no private in-channel prompt")

			notes := publicPosts(t, c, "C01CHAN")
			require.Len(t, notes, 1, "one public note")
			assert.Contains(t, notes[0], requestedByNoteBody, "precondition: this is the note")
			checkPublic(t, tc.display, "the pending note", notes[0])

			dms := publicPosts(t, c, "DU_APPROVER")
			require.Len(t, dms, 1, "the approver, not known to be in the channel, is sent the card directly")
			checkPrivate(t, tc.want, tc.notWant, "the direct message", dms[0])

			cached, ok := s.delivery.getRequest("req-requested-by")
			require.True(t, ok, "the request is cached for the Review modal")
			view, err := buildInteractionReviewModal(cached, "default/sess-1", testResponseURL, clickTarget{})
			require.NoError(t, err, "build the Review modal")
			modal, err := json.Marshal(view.Blocks)
			require.NoError(t, err, "encode the Review modal")
			checkPrivate(t, tc.want, tc.notWant, "the Review modal", unescapeJSONHTML(t, string(modal)))

			_, err = s.Send(context.Background(), sess,
				interactionEnvelope(t, channelevents.KindInteractionApplied, applied(testResponseURL)))
			require.NoError(t, err, "Send applied")

			var note, dm string
			for _, call := range c.snapshotUpdateCalls() {
				switch call.channelID {
				case "C01CHAN":
					note = unescapedBlocksJSON(t, call.opts)
				case "DU_APPROVER":
					dm = unescapedBlocksJSON(t, call.opts)
				}
			}
			require.NotEmpty(t, note, "the note is edited")
			require.NotEmpty(t, dm, "the direct message is edited")
			require.Contains(t, dm, "*Approved* by <@U_APPROVER>", "the resolved direct message is the one being checked")
			checkPrivate(t, tc.want, tc.notWant, "the resolved direct message", dm)
			checkPublic(t, tc.display, "the resolved note", note)
			for _, body := range bodies.values() {
				checkPublic(t, tc.display, "the response_url edit", unescapeJSONHTML(t, body))
			}
			assert.Len(t, c.lookupByEmailCalls, tc.wantLookups,
				"the requester resolves once, when the prompt is sent; the modal and resolved card reuse it")
		})

		t.Run("private in-channel card: "+tc.name, func(t *testing.T) {
			bodies, srv := newResponseURLServer(t)
			defer srv.Close()
			s, c := newSender(t, i, responseURLClient(srv))
			sess := sessionWithChannel("C01CHAN", "1700000000.000100")

			_, err := s.Send(context.Background(), sess,
				interactionEnvelope(t, channelevents.KindInteractionRequest, requestedByToolApproval(tc.requester, false)))
			require.NoError(t, err, "Send request")
			require.Len(t, c.postEphemeralCalls, 1, "the approver receives the prompt")
			pending := unescapedBlocksJSON(t, c.postEphemeralCalls[0].options)

			_, err = s.Send(context.Background(), sess,
				interactionEnvelope(t, channelevents.KindInteractionApplied, applied(testResponseURL)))
			require.NoError(t, err, "Send applied")
			posted := bodies.values()
			require.Len(t, posted, 1, "the clicker's prompt is replaced via response_url")
			resolved := unescapeJSONHTML(t, posted[0])
			require.Contains(t, resolved, "*Approved* by <@U_APPROVER>", "the resolved card is the one being checked")

			checkPrivate(t, tc.want, tc.notWant, "the pending card", pending)
			checkPrivate(t, tc.want, tc.notWant, "the approved card", resolved)
			assert.Len(t, c.lookupByEmailCalls, tc.wantLookups,
				"the requester resolves once, when the prompt is sent; the resolved card reuses it")
		})
	}
}

// TestReviewModalAfterARestartNamesTheRequester verifies the Review modal
// names the requester when this process no longer has the request cached (a
// restart) and the card is read back from its durable record. That record is
// the payload as published, so its "Requested by" mention has never been
// resolved; the modal resolves it, as delivery does, rather than showing the
// bare email.
func TestReviewModalAfterARestartNamesTheRequester(t *testing.T) {
	withRealCategories(t)
	requester := &channelevents.InteractionField{
		Label: "Requested by", Value: "bob@corp.example",
		Mentions: []channelevents.ExternalIdentity{{
			Kind: identity.KindSlack, Email: "bob@corp.example",
			Subject: identity.Subject("user:" + emailCanonical("bob@corp.example")),
		}},
	}
	stored := requestedByToolApproval(requester, true)
	reviewer := &fakeReviewer{answer: channelkinds.InteractionReviewAnswer{Allowed: true, Request: &stored}}
	l, openedViews, _ := newReviewListener(t, reviewer)
	l.ephemeralClient = &fakeSlackClient{lookupByEmail: map[string]*slackapi.User{
		"bob@corp.example": {ID: "U_BOB", Profile: slackapi.UserProfile{Email: "bob@corp.example"}},
	}}

	handled, err := l.handleInteractionReviewClick(context.Background(),
		reviewClick("U_APPROVER", stored.RequestRef, stored.Category))
	require.NoError(t, err)
	require.True(t, handled)

	views := openedViews()
	require.Len(t, views, 1, "the modal opens from the durable record")
	rendered := unescapeJSONHTML(t, blocksJSON(t, views[0].Blocks.BlockSet))
	assert.Contains(t, rendered, "*Requested by*: <@U_BOB>", "the requester is a live mention")
	assert.NotContains(t, rendered, "bob@corp.example", "not the bare email")
	assert.NotContains(t, rendered, "&lt;@U_BOB&gt;", "and not an escaped mention")
	assert.Equal(t, "bob@corp.example", stored.Fields[0].Value, "the durable record is not modified")
}
