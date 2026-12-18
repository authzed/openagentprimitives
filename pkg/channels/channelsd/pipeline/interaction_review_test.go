package pipeline

import (
	"context"
	"encoding/json"
	"errors"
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

// newReviewFixture builds a pipeline over an approver-policy category whose
// bound handler approves and counts its calls, with the approver holding
// standing. A test flips the returned fake to act as somebody without it.
func newReviewFixture(t *testing.T) (reviewFixture, *fakeAuthz, *int) {
	t.Helper()
	registerInteractionCategory(t, channelinteractions.DecideApprovers)
	calls := new(int)
	channelinteractions.Bind(fixtureInteractionCategory,
		trackingHandler(calls, channelinteractions.Outcome{Result: channelevents.OutcomeApproved}, nil))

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
	return f, authzFake, calls
}

// restarted returns the fixture as a fresh process sees it: a new pipeline
// with an empty resolved cache over the same durable memory.
func (f reviewFixture) restarted(t *testing.T, authzFake *fakeAuthz) reviewFixture {
	t.Helper()
	f.nats = &fakeNATS{}
	f.p = newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_APPROVER"), authzFake, f.nats)
	f.p.Now = func() time.Time { return f.now }
	f.p.Mem = f.mem
	return f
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
			f, authzFake, calls := newReviewFixture(t)
			tc.state.arrange(t, f)

			clicker := f.approver
			if !tc.approver {
				authzFake.checkApproveResult = false
				clicker = channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_BYSTANDER", Email: "bystander@example.com"}
			}
			scope := promptScope(f.sessKey.Namespace, f.sessKey.Name)
			recordBefore, foundBefore, err := parkedprompt.Find(context.Background(), f.mem, scope, "req-1")
			require.NoError(t, err)
			callsBefore, publishedBefore := *calls, len(f.nats.subjects)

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
			assert.Equal(t, callsBefore, *calls, "a review never runs the decision handler")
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

// TestDecisionClickLearnsTheRequestsStateOnlyWithStanding verifies a decision
// click is told what became of a request only if the clicker could have
// decided it. Decision buttons can sit on a public message, so somebody
// without standing gets the standing check's refusal — never who decided,
// never how, never that it expired — and causes nothing: no handler run, no
// outcome published, no change to the request's record. Somebody with
// standing gets the same answers as before, and the settling a real decision
// click does on the way still happens for them.
func TestDecisionClickLearnsTheRequestsStateOnlyWithStanding(t *testing.T) {
	cases := []struct {
		state reviewState
		// afterRestart clicks in a fresh process, where only the durable
		// record says the request was resolved.
		afterRestart bool
		standing     bool
		outcome      string
		wantClass    string
		// wantDecider says the rejection names the approver who resolved it.
		wantDecider bool
		// wantDelivered says the click delivers the recorded resolution.
		wantDelivered bool
	}{
		{state: reviewStateResolved, standing: true, outcome: "told it is already resolved, by whom and how",
			wantClass: "already_resolved", wantDecider: true},
		{state: reviewStateResolved, afterRestart: true, standing: true, outcome: "told it is already resolved",
			wantClass: "already_resolved"},
		{state: reviewStateDurablyExpired, standing: true, outcome: "told it expired",
			wantClass: "expired"},
		{state: reviewStateResolutionUndelivered, standing: true, outcome: "told it is already resolved, and the recorded resolution is delivered",
			wantClass: "already_resolved", wantDelivered: true},

		{state: reviewStateResolved, outcome: "not authorized, naming no approver and no outcome", wantClass: "not_authorized"},
		{state: reviewStateResolved, afterRestart: true, outcome: "not authorized, not that it was resolved", wantClass: "not_authorized"},
		{state: reviewStateDurablyExpired, outcome: "not authorized, not that it expired", wantClass: "not_authorized"},
		{state: reviewStateResolutionUndelivered, outcome: "not authorized, and the recorded resolution is not delivered", wantClass: "not_authorized"},
		{state: reviewStatePastDeadline, outcome: "not authorized, and the request is not retired", wantClass: "not_authorized"},
	}
	for _, tc := range cases {
		who, where := "clicker without standing", ""
		if tc.standing {
			who = "clicker with standing"
		}
		if tc.afterRestart {
			where = " (after a restart)"
		}
		t.Run(who+", request "+tc.state.name+where+": "+tc.outcome, func(t *testing.T) {
			f, authzFake, calls := newReviewFixture(t)
			tc.state.arrange(t, f)
			if tc.afterRestart {
				f = f.restarted(t, authzFake)
			}

			clicker := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_SECOND", Email: "second@example.com"}
			authzFake.checkApproveResult = tc.standing
			scope := promptScope(f.sessKey.Namespace, f.sessKey.Name)
			recordBefore, _, err := parkedprompt.Find(context.Background(), f.mem, scope, "req-1")
			require.NoError(t, err)
			callsBefore := *calls
			f.nats.subjects, f.nats.payloads = nil, nil

			require.NoError(t, f.p.HandleInteractionDecision(context.Background(),
				mustBuildInteractionDecision(t, f.sessKey, fixtureInteractionCategory, "req-1", "approve", clicker)),
				"a refused click is a rejection, not a pipeline error")

			assert.Equal(t, callsBefore, *calls, "the handler never runs for a request that is already settled, or for somebody without standing")
			rej := findInteractionDecisionRejected(t, f.nats)
			assert.Equal(t, tc.wantClass, rej.Class)
			assert.Equal(t, clicker.ExternalID, rej.Clicker.ExternalID, "the answer is addressed to the clicker")
			if tc.wantDecider {
				require.NotNil(t, rej.OriginalDecider)
				assert.Equal(t, f.approver.ExternalID, rej.OriginalDecider.ExternalID)
				assert.Equal(t, channelevents.OutcomeApproved, rej.OriginalOutcome)
			} else {
				assert.Nil(t, rej.OriginalDecider, "nobody is named")
				assert.Empty(t, rej.OriginalOutcome, "no outcome is given")
			}

			recordAfter, _, err := parkedprompt.Find(context.Background(), f.mem, scope, "req-1")
			require.NoError(t, err)
			if tc.wantDelivered {
				assert.True(t, sawPublishedKind(f.nats, channelevents.KindInteractionApplied), "the recorded resolution is delivered")
				assert.False(t, recordAfter.ResolutionPending, "and marked delivered")
				return
			}
			assert.False(t, sawPublishedKind(f.nats, channelevents.KindInteractionApplied), "no outcome is published")
			assert.Len(t, f.nats.subjects, 1, "the refusal is the only thing published")
			assert.Equal(t, recordBefore, recordAfter, "the request's record is exactly as it was")
			if !tc.standing {
				assert.NotContains(t, rej.Reason, "resolved", "the refusal does not say the request was resolved")
				assert.NotContains(t, rej.Reason, "expired", "or that it expired")
			}
		})
	}
}

// TestRetriedClickByTheApproverGetsTheIdempotentAnswer verifies the original
// approver pressing the button again — a double click, a retry after a slow
// reply — is still told the request is already resolved, by them, and that
// the handler does not run a second time.
func TestRetriedClickByTheApproverGetsTheIdempotentAnswer(t *testing.T) {
	cases := []struct {
		name         string
		afterRestart bool
		wantDecider  bool
	}{
		{name: "same process: already resolved, naming them", wantDecider: true},
		{name: "after a restart: already resolved", afterRestart: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, authzFake, calls := newReviewFixture(t)
			reviewStateResolved.arrange(t, f)
			require.Equal(t, 1, *calls, "the first click runs the handler")
			if tc.afterRestart {
				f = f.restarted(t, authzFake)
			}
			f.nats.subjects, f.nats.payloads = nil, nil

			require.NoError(t, f.p.HandleInteractionDecision(context.Background(),
				mustBuildInteractionDecision(t, f.sessKey, fixtureInteractionCategory, "req-1", "approve", f.approver)))

			assert.Equal(t, 1, *calls, "the handler does not run again")
			assert.False(t, sawPublishedKind(f.nats, channelevents.KindInteractionApplied), "no second outcome is published")
			rej := findInteractionDecisionRejected(t, f.nats)
			assert.Equal(t, "already_resolved", rej.Class)
			assert.Equal(t, tc.wantDecider, rej.OriginalDecider != nil)
		})
	}
}

// TestReviewInteractionGivesUpWaitingAtItsDeadline verifies a review does not
// queue indefinitely behind a slow decision on the same request lock: when its
// caller's deadline passes first it returns that deadline's error promptly,
// so the surface can tell the clicker to try again while that still helps.
func TestReviewInteractionGivesUpWaitingAtItsDeadline(t *testing.T) {
	f, _, _ := newReviewFixture(t)
	reviewStatePending.arrange(t, f)
	query := channelkinds.InteractionReviewQuery{
		Session:    channelevents.SessionRef{Namespace: f.sessKey.Namespace, Name: f.sessKey.Name},
		Category:   fixtureInteractionCategory,
		RequestRef: "req-1",
		Clicker:    f.approver,
	}

	// Somebody else holds the request's lock, as a decision in flight would.
	release := f.p.lockInteraction(f.sessKey.Namespace, f.sessKey.Name, "req-1")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	got, err := f.p.ReviewInteraction(ctx, query)
	waited := time.Since(started)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, got.Allowed, "a review that could not be completed allows nothing")
	assert.Less(t, waited, 2*time.Second, "it gives up at its deadline rather than waiting for the lock")

	// Once the lock is free the same review goes through.
	release()
	got, err = f.p.ReviewInteraction(context.Background(), query)
	require.NoError(t, err)
	assert.True(t, got.Allowed)
}

// TestSettledRequestWhoseStandingCannotBeEvaluated verifies what a click gets
// when the request is already settled and the standing check cannot give an
// answer at all — the authorization service errors, or the policy needs a
// stored request that is gone.
//
// A decision click then gets one neutral answer, the same for everybody: the
// request is no longer open. It names nobody, gives no outcome and does not
// say whether the request expired, so somebody without standing still learns
// nothing they could not see from the request no longer accepting clicks —
// while an approver's repeated click during an outage is not a pipeline
// error, and a requester re-clicking is not told they were never authorized.
//
// It is not a general relaxation. A request that is still OPEN keeps failing
// closed, and a review reveals nothing in any of these cases.
func TestSettledRequestWhoseStandingCannotBeEvaluated(t *testing.T) {
	requester := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_REQUESTER", Email: "requester@example.com"}
	other := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_OTHER", Email: "other@example.com"}
	authzDown := errors.New("authorization service unreachable")
	closed := "no_longer_open"

	cases := []struct {
		name   string
		policy channelinteractions.DeciderPolicy
		// settled leaves a tombstone for the request before the click:
		// "resolved" by a decision, "expired" by a timeout, "" for still open.
		settled string
		// keepEnvelope says the tombstone still holds the request.
		keepEnvelope bool
		// noRecord leaves nothing stored for the request at all.
		noRecord bool
		authzErr error
		clicker  channelevents.ExternalIdentity
		// review asks to read the request instead of deciding it.
		review bool

		wantErr bool
		// wantClass is the rejection (or review refusal) class.
		wantClass string
	}{
		{name: "approver policy, already resolved, authorization errors, decision click: no longer open",
			policy: channelinteractions.DecideApprovers, settled: "resolved", keepEnvelope: true, authzErr: authzDown, clicker: other, wantClass: closed},
		{name: "approver policy, expired, authorization errors, decision click: no longer open, not that it expired",
			policy: channelinteractions.DecideApprovers, settled: "expired", keepEnvelope: true, authzErr: authzDown, clicker: other, wantClass: closed},
		{name: "requester policy, already resolved, stored request gone, the requester clicks again: no longer open",
			policy: channelinteractions.DecideRequester, settled: "resolved", clicker: requester, wantClass: closed},
		{name: "requester policy, already resolved, stored request gone, somebody else clicks: the same no longer open",
			policy: channelinteractions.DecideRequester, settled: "resolved", clicker: other, wantClass: closed},
		{name: "requester policy, already resolved, stored request kept, somebody else clicks: not authorized",
			policy: channelinteractions.DecideRequester, settled: "resolved", keepEnvelope: true, clicker: other, wantClass: "not_authorized"},
		{name: "requester policy, already resolved, stored request kept, the requester clicks again: already resolved",
			policy: channelinteractions.DecideRequester, settled: "resolved", keepEnvelope: true, clicker: requester, wantClass: "already_resolved"},

		{name: "approver policy, still open, authorization errors, decision click: pipeline error, as before",
			policy: channelinteractions.DecideApprovers, keepEnvelope: true, authzErr: authzDown, clicker: other, wantErr: true},
		{name: "requester policy, still open, nothing stored, decision click: not authorized, as before",
			policy: channelinteractions.DecideRequester, noRecord: true, clicker: requester, wantClass: "not_authorized"},

		{name: "approver policy, already resolved, authorization errors, review: error, nothing revealed",
			policy: channelinteractions.DecideApprovers, settled: "resolved", keepEnvelope: true, authzErr: authzDown, clicker: other, review: true, wantErr: true},
		{name: "requester policy, already resolved, stored request gone, review: the generic refusal",
			policy: channelinteractions.DecideRequester, settled: "resolved", clicker: requester, review: true, wantClass: "not_authorized"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registerInteractionCategory(t, tc.policy)
			calls := 0
			channelinteractions.Bind(fixtureInteractionCategory,
				trackingHandler(&calls, channelinteractions.Outcome{Result: channelevents.OutcomeApproved}, nil))
			sessKey := sessKeyForFixture()
			natsRec := &fakeNATS{}
			authzFake := &fakeAuthz{checkApproveResult: true, checkApproveErr: tc.authzErr}
			p := newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_REQUESTER"), authzFake, natsRec)
			mem := newTestMemory(t)
			p.Mem = mem
			scope := promptScope(sessKey.Namespace, sessKey.Name)

			// The durable record, written directly so each case states exactly
			// what survived: a tombstone with or without the request it was
			// noted with, a live prompt, or nothing.
			if !tc.noRecord {
				record := parkedprompt.Content{RequestRef: "req-1", Category: fixtureInteractionCategory}
				if tc.keepEnvelope {
					req := channelevents.InteractionRequestPayload{
						AgentSessionRef: channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name},
						Category:        fixtureInteractionCategory, RequestRef: "req-1", Lead: "fixture prompt",
						Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceRequester, Requester: &requester},
					}
					env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name, channelevents.KindInteractionRequest, req)
					require.NoError(t, err)
					record.Envelope, err = json.Marshal(env)
					require.NoError(t, err)
				}
				require.NoError(t, parkedprompt.Note(context.Background(), mem, scope, record), "note the request")
				if tc.settled != "" {
					outcome := channelevents.OutcomeApproved
					if tc.settled == "expired" {
						outcome = channelevents.OutcomeExpired
					}
					applied, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name, channelevents.KindInteractionApplied,
						channelevents.InteractionAppliedPayload{Category: fixtureInteractionCategory, RequestRef: "req-1", Outcome: outcome})
					require.NoError(t, err)
					raw, err := json.Marshal(applied)
					require.NoError(t, err)
					resolved, err := parkedprompt.ResolveWithOutcome(context.Background(), mem, scope, "req-1", raw)
					require.NoError(t, err, "tombstone the request")
					require.NoError(t, parkedprompt.ResolutionPublished(context.Background(), mem, scope, resolved))
				}
			}
			recordBefore, _, err := parkedprompt.Find(context.Background(), mem, scope, "req-1")
			require.NoError(t, err)

			var gotClass, gotReason, gotOutcome string
			var gotDecider *channelevents.ExternalIdentity
			if tc.review {
				answer, err := p.ReviewInteraction(context.Background(), channelkinds.InteractionReviewQuery{
					Session:  channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name},
					Category: fixtureInteractionCategory, RequestRef: "req-1", Clicker: tc.clicker,
				})
				if tc.wantErr {
					require.Error(t, err)
					assert.False(t, answer.Allowed)
					return
				}
				require.NoError(t, err)
				assert.False(t, answer.Allowed)
				gotClass, gotReason, gotOutcome, gotDecider = answer.Class, answer.Reason, answer.OriginalOutcome, answer.OriginalDecider
				assert.Equal(t, reviewRefusedReason, gotReason, "a review says the same thing to everybody it cannot vouch for")
			} else {
				err := p.HandleInteractionDecision(context.Background(),
					mustBuildInteractionDecision(t, sessKey, fixtureInteractionCategory, "req-1", "approve", tc.clicker))
				if tc.wantErr {
					require.Error(t, err)
					assert.False(t, sawPublishedKind(natsRec, channelevents.KindInteractionDecisionRejected), "no answer is invented for an open request")
					return
				}
				require.NoError(t, err)
				rej := findInteractionDecisionRejected(t, natsRec)
				gotClass, gotReason, gotOutcome, gotDecider = rej.Class, rej.Reason, rej.OriginalOutcome, rej.OriginalDecider
			}

			assert.Equal(t, tc.wantClass, gotClass)
			assert.Equal(t, 0, calls, "the handler never runs")
			assert.False(t, sawPublishedKind(natsRec, channelevents.KindInteractionApplied), "no outcome is published")
			recordAfter, _, err := parkedprompt.Find(context.Background(), mem, scope, "req-1")
			require.NoError(t, err)
			assert.Equal(t, recordBefore, recordAfter, "the request's record is exactly as it was")
			if tc.wantClass == closed {
				assert.Equal(t, requestNoLongerOpenReason, gotReason)
				assert.Nil(t, gotDecider, "nobody is named")
				assert.Empty(t, gotOutcome, "no outcome is given")
				for _, leak := range []string{"resolved", "expired", "approved", "denied"} {
					assert.NotContains(t, gotReason, leak, "the answer does not say what became of the request")
				}
			}
		})
	}
}
