package agentsession

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	lifecyclekind "github.com/authzed/openagentprimitives/pkg/memory/kinds/lifecycle"
)

// The operator's answer to a budget-extension ask must fold AFTER the runner's
// ask of the same turn; stamped at the turn's start it would be folded first,
// ignored as not-yet-parked, and leave the session parked forever in the log.
func TestApplyEvent_BudgetExtensionAnswerFoldsAfterTheRunnersAsk(t *testing.T) {
	cases := []struct {
		name   string
		answer lifecyclecore.Event
		want   string
	}{
		{name: "granted: folds to Pending", answer: lifecyclecore.BudgetExtensionGranted{}, want: spiceboxv1alpha1.AgentSessionPhasePending},
		{name: "declined: folds to Failed", answer: lifecyclecore.BudgetExtensionDeclined{}, want: spiceboxv1alpha1.AgentSessionPhaseFailed},
		{name: "timed out: folds to Failed", answer: lifecyclecore.BudgetExtensionTimedOut{}, want: spiceboxv1alpha1.AgentSessionPhaseFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			r := &Reconciler{LifecycleMemory: memory.NewLocal(inmem.NewBackend())}
			sess := seqSession()
			sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
			require.NoError(t, lifecyclekind.Append(ctx, r.LifecycleMemory, lifecycleScope(sess),
				lifecyclecore.BudgetExtensionAsked{}, time.Now().UTC(), lifecyclekind.OrderKey{
					Seq:        channelevents.PackSeq(3, channelevents.SeqBlockEnd),
					Region:     string(lifecyclecore.RegionRunner),
					SessionUID: string(sess.UID),
				}), "seed the runner's ask")

			require.NoError(t, r.applyEvent(ctx, sess, tc.answer))
			assert.Equal(t, tc.want, sess.Status.Phase)

			events, err := lifecyclekind.Events(ctx, r.LifecycleMemory, lifecycleScope(sess))
			require.NoError(t, err)
			assert.Equal(t, tc.want, derivePhase(lifecyclecore.Fold(events)), "the re-folded log agrees")
		})
	}
}

// Ask, grant, ask again, decline, all within one runner turn: the re-folded log
// must still end Failed although both asks sort ahead of both answers.
func TestApplyEvent_RepeatedBudgetExtensionAsksInOneTurnFoldToFailed(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	r := &Reconciler{LifecycleMemory: memory.NewLocal(inmem.NewBackend())}
	sess := seqSession()

	ask := func(n int32) {
		t.Helper()
		require.NoError(t, lifecyclekind.Append(ctx, r.LifecycleMemory, lifecycleScope(sess),
			lifecyclecore.BudgetExtensionAsked{Ask: n}, time.Now().UTC(), lifecyclekind.OrderKey{
				Seq:        channelevents.PackSeq(3, channelevents.SeqBlockEnd),
				Region:     string(lifecyclecore.RegionRunner),
				SessionUID: string(sess.UID),
			}), "seed the runner's ask %d", n)
		sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
	}

	ask(1)
	require.NoError(t, r.applyEvent(ctx, sess, lifecyclecore.BudgetExtensionGranted{Ask: 1}))
	ask(2)
	require.NoError(t, r.applyEvent(ctx, sess, lifecyclecore.BudgetExtensionDeclined{Ask: 2}))
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, sess.Status.Phase)

	events, err := lifecyclekind.Events(ctx, r.LifecycleMemory, lifecycleScope(sess))
	require.NoError(t, err)
	folded := lifecyclecore.Fold(events)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, derivePhase(folded), "the re-folded log agrees")
	assert.Equal(t, "BudgetExceeded", folded.FailureReason)
}
