// pkg/channels/channelsd/pipeline/budget_extension_interaction_test.go
//
// decideBudgetExtension — the bound decision handler for the budget_extension
// interaction category. Tests call it directly, not through
// HandleInteractionDecision: the handler performs no standing check of its own.
package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// parkedBudgetSession is a session parked on its second extension ask, with a
// two-hour offer.
func parkedBudgetSession() *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "budget-sess", Namespace: "default", UID: "uid-1"},
		Status: spiceboxv1alpha1.AgentSessionStatus{
			Phase:                spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension,
			BudgetExtensionAsks:  2,
			BudgetExtensionOffer: &metav1.Duration{Duration: 2 * time.Hour},
		},
	}
}

func budgetDecision(sess *spiceboxv1alpha1.AgentSession, ref, action string) channelinteractions.Decision {
	return channelinteractions.Decision{
		Session: channelevents.SessionRef{Namespace: sess.Namespace, Name: sess.Name},
		Payload: channelevents.InteractionDecisionPayload{
			Category:   categories.BudgetExtension,
			RequestRef: ref,
			ActionID:   action,
			Decider: channelevents.ExternalIdentity{
				Kind: "fake", ExternalID: "U_ALICE", Email: "alice@example.com",
				// A surface-supplied subject must never become the recorded decider.
				Subject: "user:someone-else",
			},
		},
	}
}

// notYetParked is the session between the runner publishing its second ask and
// writing the park: still running, one ask behind the ref on the card.
func notYetParked(s *spiceboxv1alpha1.AgentSession) {
	s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseRunning
	s.Status.BudgetExtensionAsks--
}

// interruptedPark is a finished park whose session has since moved to phase.
func interruptedPark(phase string) func(*spiceboxv1alpha1.AgentSession) {
	return func(s *spiceboxv1alpha1.AgentSession) {
		s.Status.Phase = phase
		s.Status.Conditions = []metav1.Condition{{
			Type: spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension, Status: metav1.ConditionTrue,
			Reason: spiceboxv1alpha1.ReasonAgentSessionBudget, LastTransitionTime: metav1.Now(),
		}}
	}
}

func TestDecideBudgetExtension(t *testing.T) {
	alice, err := identity.FromExternal("fake", "", "U_ALICE", "alice@example.com").Canonical()
	require.NoError(t, err)
	decidedBy := alice.String()

	currentRef := spiceboxv1alpha1.BudgetExtensionRequestRef(parkedBudgetSession())
	earlier := parkedBudgetSession()
	earlier.Status.BudgetExtensionAsks--
	earlierRef := spiceboxv1alpha1.BudgetExtensionRequestRef(earlier)
	predecessor := parkedBudgetSession()
	predecessor.UID = "uid-0"
	predecessorRef := spiceboxv1alpha1.BudgetExtensionRequestRef(predecessor)
	prior := spiceboxv1alpha1.BudgetExtensionDecision{
		RequestRef: currentRef,
		Outcome:    spiceboxv1alpha1.BudgetExtensionGranted,
		Amount:     metav1.Duration{Duration: time.Hour},
		DecidedBy:  "earlier-decider",
		DecidedAt:  metav1.NewTime(time.Date(2026, 4, 28, 11, 0, 0, 0, time.UTC)),
	}
	priorDeclined := prior
	priorDeclined.Outcome = spiceboxv1alpha1.BudgetExtensionDeclined
	priorDeclined.Amount = metav1.Duration{}

	expired := channelinteractions.Outcome{Result: channelevents.OutcomeExpired, OutcomeText: "This request is no longer open."}

	const pausing = "the agent has not finished pausing yet; try again in a moment"

	cases := []struct {
		name    string
		mutate  func(*spiceboxv1alpha1.AgentSession)
		ref     string
		action  string
		want    channelinteractions.Outcome
		wantErr string
		// wantRecorded is the status.budgetExtensions expected afterwards.
		wantRecorded []spiceboxv1alpha1.BudgetExtensionDecision
	}{
		{
			name:   "session no longer parked: expired, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) { s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseRunning },
			ref:    currentRef, action: "extend",
			want: expired,
		},
		{
			name:   "parked, ref of an earlier ask: expired, nothing written",
			ref:    earlierRef,
			action: "extend",
			want:   expired,
		},
		{
			name: "parked, same ask number of a deleted session of the same name: expired, nothing written",
			ref:  predecessorRef, action: "extend",
			want: expired,
		},
		{
			name:   "not parked, counter one behind: error so the click can be retried, nothing written",
			mutate: notYetParked,
			ref:    currentRef, action: "extend",
			wantErr: pausing,
		},
		{
			name:   "parked, counter one behind: error so the click can be retried, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) { s.Status.BudgetExtensionAsks-- },
			ref:    currentRef, action: "extend",
			wantErr: pausing,
		},
		{
			name: "failed session, ref of the next ask: expired, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				notYetParked(s)
				s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseFailed
			},
			ref: currentRef, action: "extend",
			want: expired,
		},
		{
			name: "succeeded session, ref of the next ask: expired, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				notYetParked(s)
				s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseSucceeded
			},
			ref: currentRef, action: "extend",
			want: expired,
		},
		{
			name: "granted and since un-parked, clicked again: the recorded grant is replayed, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseRunning
				s.Status.BudgetExtensions = []spiceboxv1alpha1.BudgetExtensionDecision{prior}
			},
			ref: currentRef, action: "extend",
			want:         channelinteractions.Outcome{Result: channelevents.OutcomeApproved, OutcomeText: "Extended by 1h"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{prior},
		},
		{
			name: "declined and since failed, clicked again: the recorded stop is replayed, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseFailed
				s.Status.BudgetExtensions = []spiceboxv1alpha1.BudgetExtensionDecision{priorDeclined}
			},
			ref: currentRef, action: "stop",
			want:         channelinteractions.Outcome{Result: channelevents.OutcomeDenied, OutcomeText: "Stopped"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{priorDeclined},
		},
		{
			name:   "not parked, ref of the current ask: expired, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) { s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseRunning },
			ref:    currentRef, action: "stop",
			want: expired,
		},
		{
			name: "already answered, then clicked stop: the recorded grant is reported, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.BudgetExtensions = []spiceboxv1alpha1.BudgetExtensionDecision{prior}
			},
			ref: currentRef, action: "stop",
			want:         channelinteractions.Outcome{Result: channelevents.OutcomeApproved, OutcomeText: "Extended by 1h"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{prior},
		},
		{
			name: "already declined, then clicked extend: the recorded stop is reported, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.BudgetExtensions = []spiceboxv1alpha1.BudgetExtensionDecision{priorDeclined}
			},
			ref: currentRef, action: "extend",
			want:         channelinteractions.Outcome{Result: channelevents.OutcomeDenied, OutcomeText: "Stopped"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{priorDeclined},
		},
		{
			name: "extend: grant of the offered amount recorded, approved",
			ref:  currentRef, action: "extend",
			want: channelinteractions.Outcome{Result: channelevents.OutcomeApproved, OutcomeText: "Extended by 2h"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{{
				RequestRef: currentRef,
				Outcome:    spiceboxv1alpha1.BudgetExtensionGranted,
				Amount:     metav1.Duration{Duration: 2 * time.Hour},
				DecidedBy:  decidedBy,
			}},
		},
		{
			name:   "on hold with the park outstanding, extend: grant recorded for the operator to act on after the hold",
			mutate: interruptedPark(spiceboxv1alpha1.AgentSessionPhaseHeld),
			ref:    currentRef, action: "extend",
			want: channelinteractions.Outcome{Result: channelevents.OutcomeApproved, OutcomeText: "Extended by 2h"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{{
				RequestRef: currentRef,
				Outcome:    spiceboxv1alpha1.BudgetExtensionGranted,
				Amount:     metav1.Duration{Duration: 2 * time.Hour},
				DecidedBy:  decidedBy,
			}},
		},
		{
			name:   "waiting on credentials with the park outstanding, stop: decline recorded",
			mutate: interruptedPark(spiceboxv1alpha1.AgentSessionPhaseAwaitingCredentials),
			ref:    currentRef, action: "stop",
			want: channelinteractions.Outcome{Result: channelevents.OutcomeDenied, OutcomeText: "Stopped"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{{
				RequestRef: currentRef,
				Outcome:    spiceboxv1alpha1.BudgetExtensionDeclined,
				DecidedBy:  decidedBy,
			}},
		},
		{
			name:   "on hold with the park outstanding, ref of an earlier ask: expired, nothing written",
			mutate: interruptedPark(spiceboxv1alpha1.AgentSessionPhaseHeld),
			ref:    earlierRef, action: "extend",
			want: expired,
		},
		{
			name:   "on hold with no park outstanding: expired, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) { s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseHeld },
			ref:    currentRef, action: "extend",
			want: expired,
		},
		{
			name:   "failed with the runner's park condition left True: expired, nothing written",
			mutate: interruptedPark(spiceboxv1alpha1.AgentSessionPhaseFailed),
			ref:    currentRef, action: "extend",
			want: expired,
		},
		{
			name: "stop: decline recorded with no amount, denied",
			ref:  currentRef, action: "stop",
			want: channelinteractions.Outcome{Result: channelevents.OutcomeDenied, OutcomeText: "Stopped"},
			wantRecorded: []spiceboxv1alpha1.BudgetExtensionDecision{{
				RequestRef: currentRef,
				Outcome:    spiceboxv1alpha1.BudgetExtensionDeclined,
				DecidedBy:  decidedBy,
			}},
		},
		{
			name:   "extend with no offer: error, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) { s.Status.BudgetExtensionOffer = nil },
			ref:    currentRef, action: "extend",
			wantErr: "no budget extension offer",
		},
		{
			name: "extend with a zero offer: error, nothing written",
			mutate: func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.BudgetExtensionOffer = &metav1.Duration{}
			},
			ref: currentRef, action: "extend",
			wantErr: "no budget extension offer",
		},
		{
			name: "unknown action: error, nothing written",
			ref:  currentRef, action: "approve",
			wantErr: `unknown action "approve"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := parkedBudgetSession()
			if tc.mutate != nil {
				tc.mutate(sess)
			}
			p, _, _, _, cli := newPipeline(t, sess)

			out, err := p.decideBudgetExtension(context.Background(), budgetDecision(sess, tc.ref, tc.action))
			if tc.wantErr != "" {
				if tc.wantErr == pausing {
					// The surface shows the clicker this string verbatim.
					require.EqualError(t, err, pausing)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
			} else {
				require.NoError(t, err)
				require.NoError(t, out.Validate())
				assert.Equal(t, tc.want, out)
			}

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, cli.Get(context.Background(), client.ObjectKeyFromObject(sess), &got))
			require.Len(t, got.Status.BudgetExtensions, len(tc.wantRecorded))
			for i, want := range tc.wantRecorded {
				rec := got.Status.BudgetExtensions[i]
				if want.DecidedAt.IsZero() {
					assert.True(t, rec.DecidedAt.Time.Equal(p.Now()), "DecidedAt is the pipeline clock; got %v", rec.DecidedAt)
				} else {
					assert.True(t, rec.DecidedAt.Time.Equal(want.DecidedAt.Time), "DecidedAt is unchanged; got %v", rec.DecidedAt)
				}
				rec.DecidedAt, want.DecidedAt = metav1.Time{}, metav1.Time{}
				assert.Equal(t, want, rec)
			}
			assert.Empty(t, got.Annotations[spiceboxv1alpha1.AnnotationWakeRequestedAt],
				"only the operator un-parks: this handler never requests a wake")
		})
	}
}

// TestDecideBudgetExtension_OneRecordPerRequest: a second click on the same
// request, whether it arrives afterwards or lands between the first click's
// read and its write, appends nothing and reports the recorded answer.
func TestDecideBudgetExtension_OneRecordPerRequest(t *testing.T) {
	cases := []struct {
		name string
		// decide makes two extend/stop clicks and returns the second one's result.
		decide func(t *testing.T, p *Pipeline, cli client.Client, sess *spiceboxv1alpha1.AgentSession, ref string) (channelinteractions.Outcome, error)
	}{
		{
			name: "extend applied twice: one record",
			decide: func(t *testing.T, p *Pipeline, _ client.Client, sess *spiceboxv1alpha1.AgentSession, ref string) (channelinteractions.Outcome, error) {
				_, err := p.decideBudgetExtension(context.Background(), budgetDecision(sess, ref, "extend"))
				require.NoError(t, err)
				return p.decideBudgetExtension(context.Background(), budgetDecision(sess, ref, "extend"))
			},
		},
		{
			name: "a grant lands between a stop click's read and its write: the grant stands",
			decide: func(t *testing.T, p *Pipeline, cli client.Client, sess *spiceboxv1alpha1.AgentSession, ref string) (channelinteractions.Outcome, error) {
				other, _, _, _ := newPipelineOn(t, cli)
				p.K8s = collideOnFirstStatusPatch(t, cli, func(client.Client) {
					_, err := other.decideBudgetExtension(context.Background(), budgetDecision(sess, ref, "extend"))
					require.NoError(t, err)
				})
				return p.decideBudgetExtension(context.Background(), budgetDecision(sess, ref, "stop"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := parkedBudgetSession()
			p, _, _, _, cli := newPipeline(t, sess)

			out, err := tc.decide(t, p, cli, sess, spiceboxv1alpha1.BudgetExtensionRequestRef(sess))
			require.NoError(t, err)
			assert.Equal(t, channelevents.OutcomeApproved, out.Result)

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, cli.Get(context.Background(), client.ObjectKeyFromObject(sess), &got))
			require.Len(t, got.Status.BudgetExtensions, 1)
			assert.Equal(t, spiceboxv1alpha1.BudgetExtensionGranted, got.Status.BudgetExtensions[0].Outcome)
		})
	}
}
