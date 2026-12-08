package pipeline

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/parkedprompt"
)

// The decision pipe is what a channel kind asks before it shows somebody a
// pending request's private card.
var _ channelkinds.InteractionReviewer = (*Pipeline)(nil)

// reviewState is one condition a request can be in when somebody asks to
// review it. arrange puts the fixture in that condition, acting as the
// approver, and leaves the durable record (if any) under "req-1".
type reviewState struct {
	name    string
	arrange func(t *testing.T, f reviewFixture)
}

type reviewFixture struct {
	p        *Pipeline
	mem      memory.Memory
	nats     *fakeNATS
	sessKey  client.ObjectKey
	approver channelevents.ExternalIdentity
	now      time.Time
}

func (f reviewFixture) note(t *testing.T, expiresAt *time.Time) {
	t.Helper()
	req := approversFixtureRequest(f.approver)
	req.ExpiresAt = expiresAt
	notePendingInteractionRequest(t, f.mem, f.sessKey, fixtureInteractionCategory, "req-1", req)
}

func (f reviewFixture) appliedEnvelope(t *testing.T, outcome string, by *channelevents.ExternalIdentity) channelevents.Envelope {
	t.Helper()
	env, err := channelevents.BuildEnvelope(f.sessKey.Namespace, f.sessKey.Name, channelevents.KindInteractionApplied,
		channelevents.InteractionAppliedPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: f.sessKey.Namespace, Name: f.sessKey.Name},
			Category:        fixtureInteractionCategory,
			RequestRef:      "req-1",
			Outcome:         outcome,
			DecidedBy:       by,
		})
	require.NoError(t, err, "build applied envelope")
	return env
}

var (
	reviewStatePending = reviewState{
		name:    "pending",
		arrange: func(t *testing.T, f reviewFixture) { f.note(t, nil) },
	}
	reviewStateNothingStored = reviewState{
		name:    "nothing stored (after a restart, for a category that keeps no request)",
		arrange: func(*testing.T, reviewFixture) {},
	}
	reviewStateResolved = reviewState{
		name: "already resolved by an approver",
		arrange: func(t *testing.T, f reviewFixture) {
			f.note(t, nil)
			require.NoError(t, f.p.HandleInteractionDecision(context.Background(),
				mustBuildInteractionDecision(t, f.sessKey, fixtureInteractionCategory, "req-1", "approve", f.approver)),
				"the approver decides the request")
		},
	}
	reviewStateDurablyExpired = reviewState{
		name: "durably expired",
		arrange: func(t *testing.T, f reviewFixture) {
			f.note(t, nil)
			require.NoError(t, f.p.HandleInteractionApplied(context.Background(),
				f.appliedEnvelope(t, channelevents.OutcomeExpired, nil)), "the runner reports its timeout")
		},
	}
	reviewStatePastDeadline = reviewState{
		name: "past its deadline but not yet retired",
		arrange: func(t *testing.T, f reviewFixture) {
			deadline := f.now.Add(-8 * time.Minute)
			f.note(t, &deadline)
		},
	}
	reviewStateResolutionUndelivered = reviewState{
		name: "resolved, with the resolution recorded but not yet delivered",
		arrange: func(t *testing.T, f reviewFixture) {
			f.note(t, nil)
			raw, err := json.Marshal(f.appliedEnvelope(t, channelevents.OutcomeApproved, &f.approver))
			require.NoError(t, err)
			_, err = parkedprompt.ResolveWithOutcome(context.Background(), f.mem,
				promptScope(f.sessKey.Namespace, f.sessKey.Name), "req-1", raw)
			require.NoError(t, err, "freeze the resolution without delivering it")
		},
	}
)

// TestReviewInteraction verifies the two promises a review makes to a caller
// who may be anybody able to see a public message.
//
// It reveals the request's state only to somebody who could decide it: a
// clicker without standing gets ONE answer, identical whether the request is
// pending, resolved, expired or gone — never who decided, never how. And it
// is read-only for everybody: whatever state it finds, it writes nothing,
// publishes nothing and runs no handler.
func TestReviewInteraction(t *testing.T) {
	refused := channelkinds.InteractionReviewAnswer{Class: "not_authorized", Reason: reviewRefusedReason}
	cases := []struct {
		state reviewState
		// approver says whether the clicker has standing.
		approver bool
		outcome  string
		// want is the whole expected answer, except Request.
		want channelkinds.InteractionReviewAnswer
		// wantRequest says whether the durable request is handed back.
		wantRequest bool
		// wantDecider says the answer names the approver who resolved it.
		wantDecider bool
	}{
		{state: reviewStatePending, approver: true, outcome: "allowed, with the request to show",
			want: channelkinds.InteractionReviewAnswer{Allowed: true}, wantRequest: true},
		{state: reviewStateNothingStored, approver: true, outcome: "allowed, with nothing to show",
			want: channelkinds.InteractionReviewAnswer{Allowed: true}},
		{state: reviewStateResolved, approver: true, outcome: "told it is already resolved, by whom and how",
			want:        channelkinds.InteractionReviewAnswer{Class: "already_resolved", Reason: "already resolved", OriginalOutcome: channelevents.OutcomeApproved},
			wantDecider: true},
		{state: reviewStateDurablyExpired, approver: true, outcome: "told it expired",
			want: channelkinds.InteractionReviewAnswer{Class: "expired", Reason: expiredDecisionReason}},
		{state: reviewStatePastDeadline, approver: true, outcome: "told it expired, and the request is not retired by the review",
			want: channelkinds.InteractionReviewAnswer{Class: "expired", Reason: expiredDecisionReason}},
		{state: reviewStateResolutionUndelivered, approver: true, outcome: "told it is already resolved, and the resolution is not delivered by the review",
			want: channelkinds.InteractionReviewAnswer{Class: "already_resolved", Reason: "already resolved"}},

		{state: reviewStatePending, outcome: "the one generic refusal"},
		{state: reviewStateNothingStored, outcome: "the one generic refusal"},
		{state: reviewStateResolved, outcome: "the one generic refusal, naming no approver and no outcome"},
		{state: reviewStateDurablyExpired, outcome: "the one generic refusal, not that it expired"},
		{state: reviewStatePastDeadline, outcome: "the one generic refusal, and nothing is written"},
		{state: reviewStateResolutionUndelivered, outcome: "the one generic refusal, and nothing is published"},
	}
	for _, tc := range cases {
		who := "non-approver"
		if tc.approver {
			who = "approver"
		} else {
			tc.want = refused
		}
		t.Run(who+", request "+tc.state.name+": "+tc.outcome, func(t *testing.T) {
			registerInteractionCategory(t, channelinteractions.DecideApprovers)
			calls := 0
			channelinteractions.Bind(fixtureInteractionCategory,
				trackingHandler(&calls, channelinteractions.Outcome{Result: channelevents.OutcomeApproved}, nil))

			authzFake := &fakeAuthz{checkApproveResult: true}
			f := reviewFixture{
				nats:     &fakeNATS{},
				mem:      newTestMemory(t),
				sessKey:  sessKeyForFixture(),
				approver: channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_APPROVER", Email: "approver@example.com"},
				// The resolved cache compares against the wall clock; see
				// TestHandleInteractionDecision_SecondDecision_IsSpectator.
				now: time.Now(),
			}
			f.p = newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_APPROVER"), authzFake, f.nats)
			f.p.Now = func() time.Time { return f.now }
			f.p.Mem = f.mem
			tc.state.arrange(t, f)

			clicker := f.approver
			if !tc.approver {
				authzFake.checkApproveResult = false
				clicker = channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_BYSTANDER", Email: "bystander@example.com"}
			}
			scope := promptScope(f.sessKey.Namespace, f.sessKey.Name)
			recordBefore, foundBefore, err := parkedprompt.Find(context.Background(), f.mem, scope, "req-1")
			require.NoError(t, err)
			callsBefore, publishedBefore := calls, len(f.nats.subjects)

			got, err := f.p.ReviewInteraction(context.Background(), channelkinds.InteractionReviewQuery{
				Session:    channelevents.SessionRef{Namespace: f.sessKey.Namespace, Name: f.sessKey.Name},
				Category:   fixtureInteractionCategory,
				RequestRef: "req-1",
				Clicker:    clicker,
			})
			require.NoError(t, err, "ReviewInteraction")

			assert.Equal(t, tc.wantRequest, got.Request != nil, "request handed back")
			if tc.wantDecider {
				require.NotNil(t, got.OriginalDecider, "an approver is told who resolved it")
				assert.Equal(t, f.approver.ExternalID, got.OriginalDecider.ExternalID)
			} else {
				assert.Nil(t, got.OriginalDecider, "nobody is named")
			}
			got.Request, got.OriginalDecider = nil, nil
			assert.Equal(t, tc.want, got)

			// Read-only, for every caller and every state.
			assert.Equal(t, callsBefore, calls, "a review never runs the decision handler")
			assert.Equal(t, publishedBefore, len(f.nats.subjects), "a review publishes nothing")
			recordAfter, foundAfter, err := parkedprompt.Find(context.Background(), f.mem, scope, "req-1")
			require.NoError(t, err)
			assert.Equal(t, foundBefore, foundAfter, "a review neither creates nor removes the request's record")
			assert.Equal(t, recordBefore, recordAfter, "a review leaves the request's record exactly as it was")
		})
	}
}

// TestReviewRefusalDoesNotDependOnThePolicy verifies the generic refusal holds
// for every way the standing check can turn somebody away, including the ones
// whose decision-path wording describes the request ("addressed to someone
// else", "the original request is no longer available").
func TestReviewRefusalDoesNotDependOnThePolicy(t *testing.T) {
	requester := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_REQUESTER", Email: "requester@example.com"}
	bystander := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_BYSTANDER", Email: "bystander@example.com"}
	cases := []struct {
		name   string
		policy channelinteractions.DeciderPolicy
		// stored is the request on record, nil for none.
		stored *channelevents.InteractionRequestPayload
	}{
		{name: "requester policy, clicker is not the addressee: generic refusal", policy: channelinteractions.DecideRequester,
			stored: &channelevents.InteractionRequestPayload{Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceRequester, Requester: &requester}}},
		{name: "requester policy, no request on record: generic refusal", policy: channelinteractions.DecideRequester},
		{name: "resource-owner policy, no request on record: generic refusal", policy: channelinteractions.DecideResourceOwners},
		{name: "approver policy, clicker lacks standing: generic refusal", policy: channelinteractions.DecideApprovers},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registerInteractionCategory(t, tc.policy)
			sessKey := sessKeyForFixture()
			natsRec := &fakeNATS{}
			p := newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_REQUESTER"), &fakeAuthz{checkApproveResult: false}, natsRec)
			mem := newTestMemory(t)
			p.Mem = mem
			if tc.stored != nil {
				notePendingInteractionRequest(t, mem, sessKey, fixtureInteractionCategory, "req-1", *tc.stored)
			}

			got, err := p.ReviewInteraction(context.Background(), channelkinds.InteractionReviewQuery{
				Session:    channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name},
				Category:   fixtureInteractionCategory,
				RequestRef: "req-1",
				Clicker:    bystander,
			})
			require.NoError(t, err)
			assert.Equal(t, channelkinds.InteractionReviewAnswer{Class: "not_authorized", Reason: reviewRefusedReason}, got)
			assert.Empty(t, natsRec.subjects, "a review publishes nothing")
		})
	}
}

// TestReviewInteractionRefusesWhatItCannotCheck verifies the fail-closed
// edges: a review that cannot be tied to a registered category or a request
// is an error, never an allowance.
func TestReviewInteractionRefusesWhatItCannotCheck(t *testing.T) {
	registerInteractionCategory(t, channelinteractions.DecideApprovers)
	sessKey := sessKeyForFixture()
	p := newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_APPROVER"), &fakeAuthz{checkApproveResult: true}, &fakeNATS{})
	p.Mem = newTestMemory(t)
	sess := channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name}
	clicker := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_APPROVER", Email: "approver@example.com"}

	cases := []struct {
		name  string
		query channelkinds.InteractionReviewQuery
	}{
		{
			name:  "unknown category: error",
			query: channelkinds.InteractionReviewQuery{Session: sess, Category: "no_such_category", RequestRef: "req-1", Clicker: clicker},
		},
		{
			name:  "missing request ref: error",
			query: channelkinds.InteractionReviewQuery{Session: sess, Category: fixtureInteractionCategory, Clicker: clicker},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.ReviewInteraction(context.Background(), tc.query)
			require.Error(t, err)
			assert.False(t, got.Allowed)
			assert.Nil(t, got.Request)
		})
	}
}

// TestDecisionButtonOnAPublicNoteRefusesANonAdmin covers the pipe's half of a
// decision offered straight from a public message: the buttons are there for
// anybody in the conversation to press, so a press by somebody who may not
// decide must be refused to that clicker alone and must change nothing. (The
// Slack kind's half — the click carrying the note's response_url, and the
// refusal reaching only the clicker — is covered beside its sender.)
func TestDecisionButtonOnAPublicNoteRefusesANonAdmin(t *testing.T) {
	registerInteractionCategory(t, channelinteractions.DecidePlatformAdmin)
	calls := 0
	channelinteractions.Bind(fixtureInteractionCategory,
		trackingHandler(&calls, channelinteractions.Outcome{Result: channelevents.OutcomeApproved}, nil))

	sessKey := sessKeyForFixture()
	natsRec := &fakeNATS{}
	// checkOwnerResult is the platform-admin answer for these fakes.
	p := newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_ADMIN"), &fakeAuthz{checkOwnerResult: false}, natsRec)
	mem := newTestMemory(t)
	p.Mem = mem
	admin := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_ADMIN", Email: "admin@example.com"}
	notePendingInteractionRequest(t, mem, sessKey, fixtureInteractionCategory, "req-1", approversFixtureRequest(admin))

	bystander := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_BYSTANDER", Email: "bystander@example.com"}
	for _, action := range []string{"approve", "deny"} {
		require.NoError(t, p.HandleInteractionDecision(context.Background(),
			mustBuildInteractionDecision(t, sessKey, fixtureInteractionCategory, "req-1", action, bystander)),
			"a refused click is a rejection, not a pipeline error")
	}

	assert.Equal(t, 0, calls, "the decision handler never runs for somebody who may not decide")
	assert.False(t, sawPublishedKind(natsRec, channelevents.KindInteractionApplied), "nothing is resolved")
	assert.Len(t, outstandingPrompts(t, p, sessKey), 1, "the request is still pending for a real admin")

	rej := findInteractionDecisionRejected(t, natsRec)
	assert.Equal(t, "not_authorized", rej.Class)
	assert.Equal(t, bystander.ExternalID, rej.Clicker.ExternalID, "the refusal is addressed to whoever clicked")
	assert.Equal(t, "https://hooks.slack.example/req-1", rej.ResponseRef,
		"and carries the click's response handle, so the surface can answer that person privately")
	assert.Nil(t, rej.OriginalDecider)
	assert.Empty(t, rej.OriginalOutcome)
}
