package agentsession

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	lifecyclekind "github.com/authzed/openagentprimitives/pkg/memory/kinds/lifecycle"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
)

var budgetExtensionNow = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

// recordingRunnerFactory counts Start and Stop, and notes the persisted
// maxDuration each Start's runner would read.
type recordingRunnerFactory struct {
	noopRunnerFactory
	c      client.Client
	starts []time.Duration
	stops  int
}

func (f *recordingRunnerFactory) Start(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, _ *spiceboxv1alpha1.AgentClass, _ StartOpts) error {
	var got spiceboxv1alpha1.AgentSession
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(sess), &got); err != nil {
		return err
	}
	f.starts = append(f.starts, got.Status.EffectiveSettings.Budget.MaxDuration.Duration)
	return nil
}

func (f *recordingRunnerFactory) Stop(context.Context, *spiceboxv1alpha1.AgentSession) error {
	f.stops++
	return nil
}

// parkedSession is a session whose runner finished parking on its first ask
// parkedFor before budgetExtensionNow, with its prompt delivered.
func parkedSession(parkedFor time.Duration, mutate ...func(*spiceboxv1alpha1.AgentSession)) *spiceboxv1alpha1.AgentSession {
	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name: "s1", Namespace: "default", UID: "uid-1",
			Finalizers: []string{spiceboxv1alpha1.FinalizerAgentSession},
		},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			Class:  "cls",
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "do the task"},
		},
	}
	runnerParks(sess, 1, budgetExtensionNow.Add(-parkedFor))
	deliverPrompt(sess)
	for _, m := range mutate {
		m(sess)
	}
	return sess
}

// runnerParks applies what the runner's WriteAwaitingBudgetExtension writes.
func runnerParks(sess *spiceboxv1alpha1.AgentSession, ask int32, at time.Time) {
	sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
	sess.Status.BudgetExtensionAsks = ask
	apimeta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonAgentSessionBudget, LastTransitionTime: metav1.NewTime(at),
	})
}

// deliverPrompt records the current ask as pending, as channelsd does.
func deliverPrompt(sess *spiceboxv1alpha1.AgentSession) {
	sess.Status.PendingInteractions = []spiceboxv1alpha1.PendingInteraction{{
		RequestID: spiceboxv1alpha1.BudgetExtensionRequestRef(sess), Category: "budget_extension",
		RequestedAt: metav1.NewTime(budgetExtensionNow),
	}}
	apimeta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionBudgetExtensionPending, Status: metav1.ConditionTrue, Reason: "Pending",
	})
}

func losePrompt(sess *spiceboxv1alpha1.AgentSession) { sess.Status.PendingInteractions = nil }

// parkUnfinished leaves the session as the operator's own projection of the
// phase does, before the runner's status write.
func parkUnfinished(seenAt *metav1.Time) func(*spiceboxv1alpha1.AgentSession) {
	return func(sess *spiceboxv1alpha1.AgentSession) {
		sess.Status.BudgetExtensionAsks = 0
		sess.Status.Conditions = nil
		sess.Status.PendingInteractions = nil
		sess.Status.BudgetExtensionParkStartedAt = seenAt
	}
}

// decide records an owner's answer to the current ask, as channelsd does.
func decide(outcome string) func(*spiceboxv1alpha1.AgentSession) {
	return func(sess *spiceboxv1alpha1.AgentSession) {
		d := spiceboxv1alpha1.BudgetExtensionDecision{
			RequestRef: spiceboxv1alpha1.BudgetExtensionRequestRef(sess), Outcome: outcome,
			DecidedBy: "owner", DecidedAt: metav1.NewTime(budgetExtensionNow),
		}
		if outcome == spiceboxv1alpha1.BudgetExtensionGranted {
			d.Amount = metav1.Duration{Duration: 2 * time.Hour}
		}
		sess.Status.BudgetExtensions = append(sess.Status.BudgetExtensions, d)
		sess.Status.PendingInteractions = nil
		apimeta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{
			Type: spiceboxv1alpha1.AgentSessionConditionBudgetExtensionPending, Status: metav1.ConditionFalse, Reason: "Decided",
		})
	}
}

// askedAgain parks the session on its second ask, the first already granted.
func askedAgain(sess *spiceboxv1alpha1.AgentSession) {
	decide(spiceboxv1alpha1.BudgetExtensionGranted)(sess)
	sess.Status.BudgetExtensionAsks = 2
	deliverPrompt(sess)
}

func holdOnParkedSession() *spiceboxv1alpha1.SessionHold {
	return &spiceboxv1alpha1.SessionHold{
		ObjectMeta: metav1.ObjectMeta{Name: "h1", Namespace: "default"},
		Spec: spiceboxv1alpha1.SessionHoldSpec{
			SessionRef: spiceboxv1alpha1.NamespacedRef{Namespace: "default", Name: "s1"},
			Reason:     "evidence", Source: "test",
		},
	}
}

func budgetExtensionClass(maxDuration time.Duration) *spiceboxv1alpha1.AgentClass {
	return &spiceboxv1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Name: "cls", Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentClassSpec{
			IdentityMode: spiceboxv1alpha1.IdentityModeAgent,
			Model: &spiceboxv1alpha1.ModelConfig{
				Provider: "anthropic", Name: "claude-opus-4-7",
				APIKey: spiceboxv1alpha1.SecretKeyRef{Name: "llm-creds", Key: "api-key"},
			},
			SystemPrompt: spiceboxv1alpha1.PromptSource{Inline: "you are an agent"},
			Budget: &spiceboxv1alpha1.BudgetConfig{
				MaxTurns: 50, MaxTokens: 100000, MaxDuration: metav1.Duration{Duration: maxDuration},
			},
		},
		Status: spiceboxv1alpha1.AgentClassStatus{Conditions: []metav1.Condition{{
			Type: spiceboxv1alpha1.AgentClassConditionValid, Status: metav1.ConditionTrue,
			Reason: spiceboxv1alpha1.ReasonAllReferencesResolve, LastTransitionTime: metav1.Now(),
		}}},
	}
}

func newBudgetExtensionReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client, *recordingRunnerFactory) {
	t.Helper()
	c := buildFakeClient(t, objs...)
	f := &recordingRunnerFactory{c: c}
	return &Reconciler{
		Client: c, APIReader: c, Tokens: tokens.NewRegistry(),
		Memory:          memory.NewLocal(inmem.NewBackend()),
		LifecycleMemory: memory.NewLocal(inmem.NewBackend()),
		RunnerFactory:   f,
		Now:             func() time.Time { return budgetExtensionNow },
	}, c, f
}

// seedAsk appends the runner's ask to the lifecycle log, always at the same turn.
func seedAsk(ctx context.Context, t *testing.T, r *Reconciler, sess *spiceboxv1alpha1.AgentSession, ask int32) {
	t.Helper()
	require.NoError(t, lifecyclekind.Append(ctx, r.LifecycleMemory, lifecycleScope(sess),
		lifecyclecore.BudgetExtensionAsked{Ask: ask}, budgetExtensionNow, lifecyclekind.OrderKey{
			Seq:        channelevents.PackSeq(3, channelevents.SeqBlockEnd),
			Region:     string(lifecyclecore.RegionRunner),
			SessionUID: string(sess.UID),
		}), "seed the runner's ask %d", ask)
}

func loadSession(ctx context.Context, t *testing.T, c client.Client) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "s1"}, &got))
	return &got
}

func TestReconcileBudgetExtension(t *testing.T) {
	parked := spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
	failed := spiceboxv1alpha1.AgentSessionPhaseFailed
	granted, declined := spiceboxv1alpha1.BudgetExtensionGranted, spiceboxv1alpha1.BudgetExtensionDeclined
	const (
		stopped     = "MaxDurationExceeded: an owner declined to extend the time budget"
		unanswered  = "MaxDurationExceeded: no owner answered within 24h"
		incomplete  = "MaxDurationExceeded: the extension request could not be completed"
		undelivered = "MaxDurationExceeded: the extension request could not be delivered"
	)
	seen := func(ago time.Duration) *metav1.Time { return ptr.To(metav1.NewTime(budgetExtensionNow.Add(-ago))) }

	cases := []struct {
		name        string
		sess        *spiceboxv1alpha1.AgentSession
		held        bool
		wantPhase   string
		wantMsg     string // the Failed condition's
		wantRequeue time.Duration
		wantStops   int
		wantEvent   lifecyclecore.Event
	}{
		{
			name:      "granted: Pending, prior runner stopped, prompt requeue",
			sess:      parkedSession(time.Hour, decide(granted)),
			wantPhase: spiceboxv1alpha1.AgentSessionPhasePending, wantRequeue: time.Second, wantStops: 1,
			wantEvent: lifecyclecore.BudgetExtensionGranted{Ask: 1},
		},
		{
			name:      "declined: Failed with the decline message",
			sess:      parkedSession(time.Hour, decide(declined)),
			wantPhase: failed, wantMsg: stopped,
			wantEvent: lifecyclecore.BudgetExtensionDeclined{Ask: 1},
		},
		{
			name:      "declined under a hold: still parked, retried",
			sess:      parkedSession(time.Hour, decide(declined)),
			held:      true,
			wantPhase: parked, wantRequeue: budgetExtensionHoldRequeue,
		},
		{
			name:      "unanswered at 23h: still parked until the deadline",
			sess:      parkedSession(23 * time.Hour),
			wantPhase: parked, wantRequeue: time.Hour,
		},
		{
			name:      "unanswered at 25h: Failed with the timeout message",
			sess:      parkedSession(25 * time.Hour),
			wantPhase: failed, wantMsg: unanswered,
			wantEvent: lifecyclecore.BudgetExtensionTimedOut{Ask: 1},
		},
		{
			name:      "unanswered at 25h under a hold: still parked, retried",
			sess:      parkedSession(25 * time.Hour),
			held:      true,
			wantPhase: parked, wantRequeue: budgetExtensionHoldRequeue,
		},
		{
			name:      "only the previous ask was granted: ignored, still parked",
			sess:      parkedSession(time.Hour, askedAgain),
			wantPhase: parked, wantRequeue: 23 * time.Hour,
		},
		{
			name:      "second ask declined after the first was granted: Failed, event names ask 2",
			sess:      parkedSession(time.Hour, askedAgain, decide(declined)),
			wantPhase: failed, wantMsg: stopped,
			wantEvent: lifecyclecore.BudgetExtensionDeclined{Ask: 2},
		},
		{
			name:      "park first seen unfinished: untouched, checked again shortly",
			sess:      parkedSession(0, parkUnfinished(nil)),
			wantPhase: parked, wantRequeue: budgetExtensionParkRequeue,
		},
		{
			name:      "park unfinished for 30s: untouched, checked again shortly",
			sess:      parkedSession(0, parkUnfinished(seen(30*time.Second))),
			wantPhase: parked, wantRequeue: budgetExtensionParkRequeue,
		},
		{
			name:      "park unfinished with the previous ask granted: the old grant is not acted on",
			sess:      parkedSession(0, parkUnfinished(seen(30*time.Second)), decide(granted)),
			wantPhase: parked, wantRequeue: budgetExtensionParkRequeue,
		},
		{
			name:      "park unfinished for 3m: Failed as not completed",
			sess:      parkedSession(0, parkUnfinished(seen(3*time.Minute))),
			wantPhase: failed, wantMsg: incomplete,
			wantEvent: lifecyclecore.RunDurationExceeded{},
		},
		{
			name:      "park unfinished for 3m under a hold: still parked, retried",
			sess:      parkedSession(0, parkUnfinished(seen(3*time.Minute))),
			held:      true,
			wantPhase: parked, wantRequeue: budgetExtensionHoldRequeue,
		},
		{
			name:      "prompt not recorded after 30s: still parked, checked when its window ends",
			sess:      parkedSession(30*time.Second, losePrompt),
			wantPhase: parked, wantRequeue: 90 * time.Second,
		},
		{
			name:      "prompt not recorded after 3m: Failed as not delivered",
			sess:      parkedSession(3*time.Minute, losePrompt),
			wantPhase: failed, wantMsg: undelivered,
			wantEvent: lifecyclecore.BudgetExtensionTimedOut{Ask: 1},
		},
		{
			name: "after 3m only an older ask is pending: Failed as not delivered",
			sess: parkedSession(3*time.Minute, func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.BudgetExtensionAsks = 2
			}),
			wantPhase: failed, wantMsg: undelivered,
			wantEvent: lifecyclecore.BudgetExtensionTimedOut{Ask: 2},
		},
		{
			name:      "prompt pending after 3m: still parked until the deadline",
			sess:      parkedSession(3 * time.Minute),
			wantPhase: parked, wantRequeue: spiceboxv1alpha1.BudgetExtensionDeadline - 3*time.Minute,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{tc.sess}
			if tc.held {
				objs = append(objs, holdOnParkedSession())
			}
			r, c, f := newBudgetExtensionReconciler(t, objs...)
			ctx := memory.WithSystemApproval(context.Background(), "test")
			before := loadSession(ctx, t, c)

			done, res, err := r.reconcileBudgetExtension(ctx, tc.sess, nil)
			require.NoError(t, err)
			assert.True(t, done, "a parked session's reconcile ends here")
			assert.Equal(t, tc.wantRequeue, res.RequeueAfter)
			assert.Equal(t, tc.wantStops, f.stops, "runner teardowns")

			got := loadSession(ctx, t, c)
			assert.Equal(t, tc.wantPhase, got.Status.Phase)
			assert.Equal(t, before.Status.PendingInteractions, got.Status.PendingInteractions, "channelsd's field is left alone")
			assert.Equal(t,
				apimeta.IsStatusConditionTrue(before.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionBudgetExtensionPending),
				apimeta.IsStatusConditionTrue(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionBudgetExtensionPending),
				"channelsd's condition is left alone")

			events, err := lifecyclekind.Events(ctx, r.LifecycleMemory, lifecycleScope(got))
			require.NoError(t, err)
			if tc.wantEvent == nil {
				assert.Empty(t, events)
			} else {
				assert.Equal(t, []lifecyclecore.Event{tc.wantEvent}, events)
			}

			runnerCond := apimeta.IsStatusConditionTrue(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
			failedCond := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
			switch tc.wantPhase {
			case parked:
				assert.Equal(t,
					apimeta.IsStatusConditionTrue(before.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension),
					runnerCond, "the runner's condition is unchanged while parked")
				assert.Nil(t, failedCond)
			case failed:
				require.NotNil(t, failedCond)
				assert.Equal(t, metav1.ConditionTrue, failedCond.Status)
				assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBudget, failedCond.Reason)
				assert.Equal(t, tc.wantMsg, failedCond.Message)
				assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBudget, got.Status.FailureReason)
				wantParkReason := spiceboxv1alpha1.ReasonAgentSessionBudget
				if tc.wantMsg == unanswered {
					wantParkReason = spiceboxv1alpha1.ReasonBudgetExtensionTimedOut
				}
				ended := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
				require.NotNil(t, ended)
				assert.Equal(t, wantParkReason, ended.Reason, "channelsd tells an unanswered request from any other by this")
				require.NotNil(t, got.Status.FinishedAt)
				assert.True(t, got.Status.FinishedAt.Time.Equal(budgetExtensionNow))
				assert.False(t, runnerCond)
				assert.Nil(t, got.Status.BudgetExtensionParkStartedAt)
			default:
				assert.NotNil(t, got.Status.LastWakeAt)
				assert.False(t, runnerCond)
				cond := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
				require.NotNil(t, cond)
				assert.Equal(t, spiceboxv1alpha1.ReasonBudgetExtensionGranted, cond.Reason)
			}
		})
	}
}

// Any other phase is not this function's: a grant that arrives late must not
// revive a failed session.
func TestReconcileBudgetExtension_NotParkedIsNotEntered(t *testing.T) {
	for _, phase := range []string{spiceboxv1alpha1.AgentSessionPhaseFailed, spiceboxv1alpha1.AgentSessionPhaseRunning} {
		t.Run(phase+" with a granted decision: unchanged", func(t *testing.T) {
			sess := parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted), func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.Phase = phase
			})
			r, c, f := newBudgetExtensionReconciler(t, sess)
			ctx := memory.WithSystemApproval(context.Background(), "test")
			before := loadSession(ctx, t, c)

			done, res, err := r.reconcileBudgetExtension(ctx, sess, nil)
			require.NoError(t, err)
			assert.False(t, done)
			assert.Zero(t, res)
			assert.Zero(t, f.stops)
			assert.Equal(t, before, loadSession(ctx, t, c))
		})
	}
}

// The first sighting of an unfinished park starts its clock once; the runner
// finishing the park clears it, so the next ask is timed from its own start.
func TestReconcileBudgetExtension_UnfinishedParkClock(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	sess := parkedSession(0, parkUnfinished(nil))
	r, c, _ := newBudgetExtensionReconciler(t, sess)
	clock := budgetExtensionNow
	r.Now = func() time.Time { return clock }
	pass := func() *spiceboxv1alpha1.AgentSession {
		t.Helper()
		_, _, err := r.reconcileBudgetExtension(ctx, loadSession(ctx, t, c), nil)
		require.NoError(t, err)
		return loadSession(ctx, t, c)
	}

	got := pass()
	require.NotNil(t, got.Status.BudgetExtensionParkStartedAt)
	assert.True(t, got.Status.BudgetExtensionParkStartedAt.Time.Equal(budgetExtensionNow))

	clock = clock.Add(30 * time.Second)
	got = pass()
	require.NotNil(t, got.Status.BudgetExtensionParkStartedAt)
	assert.True(t, got.Status.BudgetExtensionParkStartedAt.Time.Equal(budgetExtensionNow), "the clock is not restarted")

	runnerParks(got, 1, clock)
	deliverPrompt(got)
	require.NoError(t, c.Status().Update(ctx, got))
	got = pass()
	assert.Nil(t, got.Status.BudgetExtensionParkStartedAt)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
}

// A hold lookup that fails must not be read as "no hold": Failed is final.
func TestReconcileBudgetExtension_HoldLookupErrorDoesNotFailTheSession(t *testing.T) {
	sess := parkedSession(25 * time.Hour)
	base := buildFakeClient(t, sess)
	r, _, _ := newBudgetExtensionReconciler(t)
	r.Client = interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*spiceboxv1alpha1.SessionHoldList); ok {
				return errors.New("apiserver unavailable")
			}
			return cl.List(ctx, list, opts...)
		},
	})
	ctx := memory.WithSystemApproval(context.Background(), "test")
	_, _, err := r.reconcileBudgetExtension(ctx, sess, nil)
	require.Error(t, err)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, loadSession(ctx, t, base).Status.Phase)
}

// Without a lifecycle log the prior state comes from the CR alone, which knows
// no ask number, so the request ref is all that rejects an older answer.
func TestReconcileBudgetExtension_NoLifecycleLog(t *testing.T) {
	cases := []struct {
		name      string
		mutate    []func(*spiceboxv1alpha1.AgentSession)
		wantPhase string
	}{
		{"older grant: ignored, still parked", []func(*spiceboxv1alpha1.AgentSession){askedAgain}, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension},
		{"current grant: Pending", []func(*spiceboxv1alpha1.AgentSession){decide(spiceboxv1alpha1.BudgetExtensionGranted)}, spiceboxv1alpha1.AgentSessionPhasePending},
		{"current decline: Failed", []func(*spiceboxv1alpha1.AgentSession){decide(spiceboxv1alpha1.BudgetExtensionDeclined)}, spiceboxv1alpha1.AgentSessionPhaseFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := parkedSession(time.Hour, tc.mutate...)
			r, c, _ := newBudgetExtensionReconciler(t, sess)
			r.LifecycleMemory = nil
			ctx := memory.WithSystemApproval(context.Background(), "test")
			_, _, err := r.reconcileBudgetExtension(ctx, sess, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPhase, loadSession(ctx, t, c).Status.Phase)
		})
	}
}

// Full reconciles from here on: the parked phase has to survive everything
// else Reconcile does with it.

func reconcileParked(ctx context.Context, t *testing.T, r *Reconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "s1"}})
	require.NoError(t, err)
	return res
}

// The log here holds no ask, so it folds to Pending, and the pending approval
// and the inbound message are the two other things that move a phase.
func TestReconcile_ParkedOnBudgetExtensionStaysParked(t *testing.T) {
	sess := parkedSession(time.Hour, func(s *spiceboxv1alpha1.AgentSession) {
		s.Annotations = map[string]string{
			spiceboxv1alpha1.AnnotationWakeRequestedAt: budgetExtensionNow.Format(time.RFC3339Nano),
		}
	})
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour))
	ctx := memory.WithSystemApproval(context.Background(), "test")
	require.True(t, spiceboxv1alpha1.ApprovalConditionsActive(sess), "the fixture has a pending approval")

	for range 2 {
		res := reconcileParked(ctx, t, r)
		assert.Equal(t, 23*time.Hour, res.RequeueAfter)
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, loadSession(ctx, t, c).Status.Phase)
	}
	assert.Empty(t, f.starts, "no runner is started for a parked session")
	assert.Zero(t, f.stops)
}

// A grant un-parks the session, and the runner started on a later pass reads
// the larger cap.
func TestReconcile_GrantStartsARunnerWithTheLargerCap(t *testing.T) {
	sess := parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted))
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour))
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)

	assert.Equal(t, time.Second, reconcileParked(ctx, t, r).RequeueAfter)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, loadSession(ctx, t, c).Status.Phase)
	assert.Empty(t, f.starts, "not on the pass that tears the old runner down")

	assertRunsOn(ctx, t, r, c, f)
}

// The cap was lowered during the session, so the parked runner's last report
// holds a smaller one than the session has already used. The resumed session
// reads as Running before its own runner reports, and must not be measured
// against that.
func TestReconcile_GrantIsNotMeasuredAgainstTheOldRunnersCap(t *testing.T) {
	sess := parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted), func(s *spiceboxv1alpha1.AgentSession) {
		s.Status.EnforcedMaxDuration = &metav1.Duration{Duration: time.Hour}
		s.Status.RunDuration = &metav1.Duration{Duration: time.Hour + runDurationGrace + time.Minute}
	})
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour))
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)
	reconcileParked(ctx, t, r)

	got := loadSession(ctx, t, c)
	assert.Nil(t, got.Status.EnforcedMaxDuration, "no runner is enforcing a cap")
	assert.Equal(t, sess.Status.RunDuration, got.Status.RunDuration, "the time already used still counts")
	assertRunsOn(ctx, t, r, c, f)
}

// Ask, grant, ask again and decline within one runner turn, where the log
// cannot order the second ask after the first grant.
func TestReconcile_SecondAskDeclinedInOneTurnStaysFailed(t *testing.T) {
	sess := parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted))
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour))
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)
	reconcileParked(ctx, t, r)

	got := loadSession(ctx, t, c)
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, got.Status.Phase)
	seedAsk(ctx, t, r, got, 2)
	runnerParks(got, 2, budgetExtensionNow)
	decide(spiceboxv1alpha1.BudgetExtensionDeclined)(got)
	require.NoError(t, c.Status().Update(ctx, got))

	for range 3 {
		reconcileParked(ctx, t, r)
		got = loadSession(ctx, t, c)
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBudget, got.Status.FailureReason)
	}
	assert.Empty(t, f.starts)
}

// releaseHold clears h1 the way a person releasing it does.
func releaseHold(ctx context.Context, t *testing.T, c client.Client) {
	t.Helper()
	var hold spiceboxv1alpha1.SessionHold
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "h1"}, &hold))
	hold.Status.Phase = spiceboxv1alpha1.SessionHoldPhaseReleased
	hold.Status.ReleasedBy = "user:releaser"
	require.NoError(t, c.Status().Update(ctx, &hold))
	require.True(t, hold.IsReleased())
}

// assertLogAgrees checks that the signed log on its own names the CR's phase.
func assertLogAgrees(ctx context.Context, t *testing.T, r *Reconciler, sess *spiceboxv1alpha1.AgentSession) {
	t.Helper()
	state, err := r.foldLifecycle(ctx, sess)
	require.NoError(t, err)
	assert.Equal(t, sess.Status.Phase, derivePhase(state), "the lifecycle log and the CR name the same phase")
}

// A hold interrupts a park and does not end it. The hold and its release sort
// before the runner's ask of the same turn, so the log alone never moves the
// session off Held.
func TestReconcile_ParkSurvivesAHold(t *testing.T) {
	parked := spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
	cases := []struct {
		name      string
		parkedFor time.Duration
		mutate    []func(*spiceboxv1alpha1.AgentSession)
		wantPhase string // on the pass after the release
		wantMsg   string
	}{
		{name: "granted: resumes", parkedFor: time.Hour, mutate: []func(*spiceboxv1alpha1.AgentSession){decide(spiceboxv1alpha1.BudgetExtensionGranted)}, wantPhase: spiceboxv1alpha1.AgentSessionPhasePending},
		{name: "declined: Failed", parkedFor: time.Hour, mutate: []func(*spiceboxv1alpha1.AgentSession){decide(spiceboxv1alpha1.BudgetExtensionDeclined)}, wantPhase: spiceboxv1alpha1.AgentSessionPhaseFailed, wantMsg: "MaxDurationExceeded: an owner declined to extend the time budget"},
		{name: "unanswered: parked again", parkedFor: time.Hour, wantPhase: parked},
		{name: "unanswered past the deadline: Failed", parkedFor: 25 * time.Hour, wantPhase: spiceboxv1alpha1.AgentSessionPhaseFailed, wantMsg: "MaxDurationExceeded: no owner answered within 24h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := parkedSession(tc.parkedFor, tc.mutate...)
			r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour), holdOnParkedSession())
			ctx := memory.WithSystemApproval(context.Background(), "test")
			seedAsk(ctx, t, r, sess, 1)

			reconcileParked(ctx, t, r)
			held := loadSession(ctx, t, c)
			require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseHeld, held.Status.Phase, "an owner's answer does not beat a hold")
			assert.True(t, spiceboxv1alpha1.BudgetExtensionOpen(held), "the park is still on record")
			assert.EqualValues(t, 1, held.Status.BudgetExtensionAsks)

			releaseHold(ctx, t, c)
			f.stops = 0
			reconcileParked(ctx, t, r)
			got := loadSession(ctx, t, c)
			assert.Equal(t, tc.wantPhase, got.Status.Phase)
			assert.Empty(t, f.starts, "nothing starts a runner on the way out of the hold")
			assertLogAgrees(ctx, t, r, got)
			if tc.wantMsg != "" {
				cond := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
				require.NotNil(t, cond)
				assert.Equal(t, tc.wantMsg, cond.Message)
			}
		})
	}
}

// markRunnerReady gives the session a Ready runner pod, as the kubelet would.
func markRunnerReady(ctx context.Context, t *testing.T, c client.Client, sess *spiceboxv1alpha1.AgentSession) {
	t.Helper()
	require.NoError(t, c.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: RunnerPodName(sess), Namespace: sess.Namespace},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "runner", Image: "runner:dev"}}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "runner", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}))
}

// assertRunsOn drives a resumed session with a Ready runner for three minutes:
// longer than either window that fails a park.
func assertRunsOn(ctx context.Context, t *testing.T, r *Reconciler, c client.Client, f *recordingRunnerFactory) {
	t.Helper()
	reconcileParked(ctx, t, r)
	require.NotEmpty(t, f.starts, "the runner was started")
	assert.Equal(t, 4*time.Hour, f.starts[0], "with the granted time added")
	markRunnerReady(ctx, t, c, loadSession(ctx, t, c))
	start := r.now()
	for _, after := range []time.Duration{0, time.Minute, 3 * time.Minute} {
		r.Now = func() time.Time { return start.Add(after) }
		reconcileParked(ctx, t, r)
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseRunning, loadSession(ctx, t, c).Status.Phase, "%s after the runner was ready", after)
	}
}

func TestReconcile_GrantBeforeAHoldRunsOnAfterRelease(t *testing.T) {
	sess := parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted))
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour), holdOnParkedSession())
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)
	reconcileParked(ctx, t, r)
	releaseHold(ctx, t, c)
	reconcileParked(ctx, t, r)
	assertRunsOn(ctx, t, r, c, f)
}

func TestReconcile_GrantAfterAHoldResumesTheSession(t *testing.T) {
	sess := parkedSession(time.Hour)
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour), holdOnParkedSession())
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)
	reconcileParked(ctx, t, r)
	releaseHold(ctx, t, c)

	assert.Equal(t, 23*time.Hour, reconcileParked(ctx, t, r).RequeueAfter, "the deadline still counts from the original park")
	got := loadSession(ctx, t, c)
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
	require.Len(t, got.Status.PendingInteractions, 1)
	assert.Equal(t, spiceboxv1alpha1.BudgetExtensionRequestRef(got), got.Status.PendingInteractions[0].RequestID, "the prompt is still the open one")

	decide(spiceboxv1alpha1.BudgetExtensionGranted)(got)
	require.NoError(t, c.Status().Update(ctx, got))
	reconcileParked(ctx, t, r)
	assertRunsOn(ctx, t, r, c, f)
}

// A hold reaps the runner, so a park it was part way through can never finish.
func TestReconcile_UnfinishedParkIsStillTimedAfterAHold(t *testing.T) {
	sess := parkedSession(0, parkUnfinished(ptr.To(metav1.NewTime(budgetExtensionNow.Add(-30*time.Second)))))
	r, c, f := newBudgetExtensionReconciler(t, sess, budgetExtensionClass(2*time.Hour), holdOnParkedSession())
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)
	reconcileParked(ctx, t, r)
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseHeld, loadSession(ctx, t, c).Status.Phase)
	releaseHold(ctx, t, c)

	reconcileParked(ctx, t, r)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, loadSession(ctx, t, c).Status.Phase)
	r.Now = func() time.Time { return budgetExtensionNow.Add(3 * time.Minute) }
	reconcileParked(ctx, t, r)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, loadSession(ctx, t, c).Status.Phase)
	assert.Empty(t, f.starts)
}

// The starter unlinking a credential takes a parked session to
// AwaitingCredentials. Linking it again resumes the park, not the runner.
func TestReconcile_ParkSurvivesACredentialWait(t *testing.T) {
	class := budgetExtensionClass(2 * time.Hour)
	class.Spec.IdentityMode = spiceboxv1alpha1.IdentityModeUserPassthrough
	class.Spec.MCPServers = passthroughClass().Spec.MCPServers
	sess := parkedSession(time.Hour, func(s *spiceboxv1alpha1.AgentSession) {
		s.Annotations = passthroughSession().Annotations
		apimeta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
			Type: spiceboxv1alpha1.AgentSessionConditionCredentialsReady, Status: metav1.ConditionTrue,
			Reason: spiceboxv1alpha1.ReasonUserIdentityResolved,
		})
	})
	r, c, f := newBudgetExtensionReconciler(t, sess, class, authedMCPServer())
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)

	reconcileParked(ctx, t, r)
	got := loadSession(ctx, t, c)
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingCredentials, got.Status.Phase)
	assert.True(t, spiceboxv1alpha1.BudgetExtensionOpen(got), "the park is still on record")

	require.NoError(t, c.Create(ctx, starterUserIdentity()))
	res := reconcileParked(ctx, t, r)
	got = loadSession(ctx, t, c)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
	assert.Equal(t, 23*time.Hour, res.RequeueAfter, "the deadline still counts from the original park")
	assert.Empty(t, f.starts)
	assertLogAgrees(ctx, t, r, got)
}

// A session whose class is gone still has its answers and deadline honoured.
// Only a grant waits, because the next runner's cap comes from the class.
func TestReconcile_ParkedWithoutAUsableClass(t *testing.T) {
	invalid := budgetExtensionClass(2 * time.Hour)
	invalid.Status.Conditions = nil
	parked, failed := spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, spiceboxv1alpha1.AgentSessionPhaseFailed
	seen := func(ago time.Duration) *metav1.Time { return ptr.To(metav1.NewTime(budgetExtensionNow.Add(-ago))) }
	cases := []struct {
		name        string
		sess        func() *spiceboxv1alpha1.AgentSession
		held        bool
		wantPhase   string
		wantRequeue time.Duration
	}{
		{name: "declined: Failed", sess: func() *spiceboxv1alpha1.AgentSession {
			return parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionDeclined))
		}, wantPhase: failed},
		{name: "unanswered at 25h: Failed", sess: func() *spiceboxv1alpha1.AgentSession { return parkedSession(25 * time.Hour) }, wantPhase: failed},
		{name: "prompt lost for 3m: Failed", sess: func() *spiceboxv1alpha1.AgentSession { return parkedSession(3*time.Minute, losePrompt) }, wantPhase: failed},
		{name: "park unfinished for 3m: Failed", sess: func() *spiceboxv1alpha1.AgentSession {
			return parkedSession(0, parkUnfinished(seen(3*time.Minute)))
		}, wantPhase: failed},
		{name: "park first seen unfinished: parked, checked again shortly", sess: func() *spiceboxv1alpha1.AgentSession {
			return parkedSession(0, parkUnfinished(nil))
		}, wantPhase: parked, wantRequeue: budgetExtensionParkRequeue},
		{name: "unanswered at 1h: parked, checked at the deadline", sess: func() *spiceboxv1alpha1.AgentSession { return parkedSession(time.Hour) }, wantPhase: parked, wantRequeue: 23 * time.Hour},
		{name: "declined under a hold: parked, checked again", sess: func() *spiceboxv1alpha1.AgentSession {
			return parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionDeclined))
		}, held: true, wantPhase: parked, wantRequeue: budgetExtensionHoldRequeue},
	}
	for _, class := range []struct {
		name string
		objs []client.Object
	}{{"class missing", nil}, {"class not valid", []client.Object{invalid}}} {
		for _, tc := range cases {
			t.Run(class.name+", "+tc.name, func(t *testing.T) {
				objs := []client.Object{tc.sess()}
				for _, o := range class.objs {
					objs = append(objs, o.DeepCopyObject().(client.Object))
				}
				if tc.held {
					objs = append(objs, holdOnParkedSession())
				}
				r, c, f := newBudgetExtensionReconciler(t, objs...)
				ctx := memory.WithSystemApproval(context.Background(), "test")
				assert.Equal(t, tc.wantRequeue, reconcileParked(ctx, t, r).RequeueAfter)
				assert.Equal(t, tc.wantPhase, loadSession(ctx, t, c).Status.Phase)
				assert.Empty(t, f.starts)
			})
		}
	}
}

// The gates below the class ones can also return on every pass, so each has to
// bring a parked session back by its deadline.
func TestReconcile_ParkedBehindALaterGate(t *testing.T) {
	modelRefused := &spiceboxv1alpha1.ClusterAgentSettings{
		ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterAgentSettingsName},
		Spec: spiceboxv1alpha1.SettingsSpec{
			ModelCatalog: &[]spiceboxv1alpha1.ModelCatalogEntry{{
				Name: "claude-opus-4-8", Provider: "anthropic", Default: true,
				TokenRef: &spiceboxv1alpha1.NamespacedSecretKeyRef{Namespace: "agentprimitives-system", Name: "k", Key: "token"},
			}},
			Limits: &spiceboxv1alpha1.SettingsLimits{DeniedModels: []string{"claude-opus-4-7"}},
		},
	}
	readsIdentity := provisioningGateClass()
	readsIdentity.Spec.AgentIdentity = "not-created"
	cases := []struct {
		name        string
		objs        []client.Object
		blockedOn   string // condition the gate sets False
		wantRequeue time.Duration
	}{
		{name: "settings refused: checked at the deadline", objs: []client.Object{budgetExtensionClass(2 * time.Hour), modelRefused},
			blockedOn: spiceboxv1alpha1.AgentSessionConditionSettingsAccepted, wantRequeue: 23 * time.Hour},
		{name: "AgentIdentity missing: checked with the gate's own retry", objs: []client.Object{readsIdentity},
			blockedOn: spiceboxv1alpha1.AgentSessionConditionAgentIdentityResolved, wantRequeue: mcpAgentIdentityRequeueAfter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, c, f := newBudgetExtensionReconciler(t, append(tc.objs, parkedSession(time.Hour))...)
			ctx := memory.WithSystemApproval(context.Background(), "test")
			assert.Equal(t, tc.wantRequeue, reconcileParked(ctx, t, r).RequeueAfter)
			got := loadSession(ctx, t, c)
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
			require.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, tc.blockedOn), "the gate under test stopped the pass")

			r.Now = func() time.Time { return budgetExtensionNow.Add(23 * time.Hour) }
			reconcileParked(ctx, t, r)
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, loadSession(ctx, t, c).Status.Phase, "failed at the deadline")
			assert.Empty(t, f.starts)
		})
	}
}

func TestReconcile_GrantWaitsForTheClass(t *testing.T) {
	sess := parkedSession(25*time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted))
	r, c, f := newBudgetExtensionReconciler(t, sess)
	ctx := memory.WithSystemApproval(context.Background(), "test")
	seedAsk(ctx, t, r, sess, 1)

	reconcileParked(ctx, t, r)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, loadSession(ctx, t, c).Status.Phase, "a granted session is not failed at the deadline")
	assert.Zero(t, f.stops)

	require.NoError(t, c.Create(ctx, budgetExtensionClass(2*time.Hour)))
	reconcileParked(ctx, t, r)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, loadSession(ctx, t, c).Status.Phase)
	assertRunsOn(ctx, t, r, c, f)
}

func TestPublishedBudgetExtensionOffer(t *testing.T) {
	parent := &spiceboxv1alpha1.NamespacedRef{Namespace: "default", Name: "root"}
	goal := &spiceboxv1alpha1.GoalExecutionReference{}
	cases := []struct {
		name  string
		spec  spiceboxv1alpha1.AgentSessionSpec
		offer time.Duration
		want  *metav1.Duration
	}{
		{name: "root session with an offer: published", offer: time.Hour, want: &metav1.Duration{Duration: time.Hour}},
		{name: "resolver offers nothing: none", offer: 0},
		{name: "delegated child: none", spec: spiceboxv1alpha1.AgentSessionSpec{Parent: parent}, offer: time.Hour},
		{name: "goal run: none", spec: spiceboxv1alpha1.AgentSessionSpec{GoalExecution: goal}, offer: time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &spiceboxv1alpha1.AgentSession{Spec: tc.spec}
			assert.Equal(t, tc.want, publishedBudgetExtensionOffer(sess, tc.offer))
		})
	}
}

func TestReconcile_PublishesBudgetExtensionOffer(t *testing.T) {
	parent := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "root", Namespace: "default"},
	}
	limited := &spiceboxv1alpha1.ClusterAgentSettings{
		ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterAgentSettingsName},
		Spec: spiceboxv1alpha1.SettingsSpec{Limits: &spiceboxv1alpha1.SettingsLimits{
			Budget: &spiceboxv1alpha1.SettingsBudgetCeiling{MaxDuration: metav1.Duration{Duration: 2 * time.Hour}},
		}},
	}
	cases := []struct {
		name        string
		maxDuration time.Duration
		child       bool
		extra       []client.Object
		stale       time.Duration
		want        time.Duration // 0 = absent
	}{
		{name: "root session: offered another maxDuration", maxDuration: 2 * time.Hour, want: 2 * time.Hour},
		{name: "delegated child whose root is not resolved yet: no offer", maxDuration: 2 * time.Hour, child: true, extra: []client.Object{parent}},
		{name: "no maxDuration: no offer", maxDuration: 0},
		{name: "already at the cluster limit: a stale offer is withdrawn", maxDuration: 2 * time.Hour, extra: []client.Object{limited}, stale: time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := parkedSession(0, func(s *spiceboxv1alpha1.AgentSession) {
				s.Status = spiceboxv1alpha1.AgentSessionStatus{}
				if tc.child {
					s.Spec.Parent = &spiceboxv1alpha1.NamespacedRef{Namespace: "default", Name: "root"}
				}
				if tc.stale > 0 {
					s.Status.BudgetExtensionOffer = &metav1.Duration{Duration: tc.stale}
				}
			})
			r, c, _ := newBudgetExtensionReconciler(t, append(tc.extra, sess, budgetExtensionClass(tc.maxDuration))...)
			offerWrites := 0
			r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					var body struct {
						Status map[string]json.RawMessage `json:"status"`
					}
					if err := json.Unmarshal(data, &body); err != nil {
						return err
					}
					if _, ok := body.Status["budgetExtensionOffer"]; ok {
						offerWrites++
						assert.Contains(t, body.Status, "effectiveSettings", "written together with the settings it belongs to")
					}
					return cl.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			ctx := memory.WithSystemApproval(context.Background(), "test")

			reconcileParked(ctx, t, r)
			got := loadSession(ctx, t, c)
			require.NotNil(t, got.Status.EffectiveSettings, "settings were resolved")
			if tc.want == 0 {
				assert.Nil(t, got.Status.BudgetExtensionOffer)
			} else {
				require.NotNil(t, got.Status.BudgetExtensionOffer)
				assert.Equal(t, tc.want, got.Status.BudgetExtensionOffer.Duration)
			}

			after := offerWrites
			reconcileParked(ctx, t, r)
			assert.Equal(t, after, offerWrites, "an unchanged offer is not written again")
		})
	}
}

func TestIsTerminalForPodLifecycle(t *testing.T) {
	cases := map[string]bool{
		spiceboxv1alpha1.AgentSessionPhaseSucceeded:               true,
		spiceboxv1alpha1.AgentSessionPhaseFailed:                  true,
		spiceboxv1alpha1.AgentSessionPhaseIdle:                    true,
		spiceboxv1alpha1.AgentSessionPhaseAwaitingRetry:           true,
		spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension: true,
		spiceboxv1alpha1.AgentSessionPhasePending:                 false,
		spiceboxv1alpha1.AgentSessionPhaseRunning:                 false,
	}
	for phase, want := range cases {
		assert.Equal(t, want, isTerminalForPodLifecycle(phase), phase)
	}
}

// The steady-state phase write must not demote a parked session whose log
// folds to Pending, nor revive a failed one whatever the log says.
func TestReconcilePhase_BudgetExtension(t *testing.T) {
	parked, failed := spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, spiceboxv1alpha1.AgentSessionPhaseFailed
	assert.Equal(t, parked, reconcilePhase(spiceboxv1alpha1.AgentSessionPhasePending, parked))
	assert.Equal(t, failed, reconcilePhase(spiceboxv1alpha1.AgentSessionPhasePending, failed))
	assert.Equal(t, failed, reconcilePhase(parked, failed))
}
