//go:build integration

package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelsd/pipeline"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// TestApplyApprovalStatus_DoesNotClobberLifecycle verifies that channelsd's
// approval-status write via WriteOwned does NOT delete operator-owned lifecycle
// conditions. The operator owns RunnerReady; channelsd owns the *ApprovalPending
// conditions and pending queues. After channelsd writes its surface, the
// operator's RunnerReady must survive.
func TestApplyApprovalStatus_DoesNotClobberLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	env := testenv.Shared(t)
	as := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "as-appr", Namespace: "default"},
		Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "c"},
	}
	require.NoError(t, env.Client.Create(ctx, as))

	// Stand-in for the operator: write RunnerReady=True via Status().Update().
	meta.SetStatusCondition(&as.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionRunnerReady,
		Status:             metav1.ConditionTrue,
		Reason:             "R",
		LastTransitionTime: metav1.Now(),
	})
	require.NoError(t, env.Client.Status().Update(ctx, as))

	// Read a fresh copy as `original` — the snapshot WriteOwned diffs against.
	var original spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(as), &original))

	// Build the mutated copy: add a pending interaction (a tool_approval park —
	// the channelsd-owned pending-approval surface) and the corresponding
	// ToolApprovalPending condition. All required PendingInteraction fields are
	// set so the apiserver does not prune unknown fields.
	mutated := original.DeepCopy()
	mutated.Status.PendingInteractions = []spiceboxv1alpha1.PendingInteraction{{
		RequestID:       "g1",
		Category:        "tool_approval",
		ApproverSubject: "agentsession:default/as-appr#approve",
		RequestRef:      "g1",
		RequestedAt:     metav1.Now(),
		Summary:         "test_tool",
	}}
	meta.SetStatusCondition(&mutated.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionToolApprovalPending,
		Status:             metav1.ConditionTrue,
		Reason:             "P",
		LastTransitionTime: metav1.Now(),
	})
	require.NoError(t, pipeline.ApplyApprovalStatusForTest(ctx, env.Client, mutated, &original))

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(as), &got))
	assert.NotNil(t, meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRunnerReady),
		"channelsd write must NOT clobber the operator's RunnerReady")
	assert.NotNil(t, meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionToolApprovalPending),
		"ToolApprovalPending condition must be present after channelsd write")
	assert.Len(t, got.Status.PendingInteractions, 1, "pending interaction must be persisted")
}

// TestApplyApprovalStatus_ConflictsWhenTheSessionChangedSinceItWasRead checks
// the locked approval write against a real apiserver, which is the only thing
// that can prove the optimistic lock: a status merge patch carrying the
// resourceVersion the caller read, and both a queue and a condition, must be
// refused whole once another writer has parked a request — and land when
// recomputed from a fresh read. The fake client's resourceVersion check is an
// imitation of this.
func TestApplyApprovalStatus_ConflictsWhenTheSessionChangedSinceItWasRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const cond = spiceboxv1alpha1.AgentSessionConditionToolApprovalPending

	env := testenv.Shared(t)
	as := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "as-appr-locked", Namespace: "default"},
		Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "c"},
	}
	require.NoError(t, env.Client.Create(ctx, as))
	key := client.ObjectKeyFromObject(as)

	pending := func(id string) spiceboxv1alpha1.PendingInteraction {
		return spiceboxv1alpha1.PendingInteraction{
			RequestID: id, Category: "tool_approval", RequestRef: id,
			ApproverSubject: "agentsession:default/as-appr-locked#approve",
			RequestedAt:     metav1.Now(), Summary: "test_tool",
		}
	}
	// park appends id and sets the condition True, from a fresh read.
	park := func(id string) {
		var cur spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, key, &cur), "read before parking %s", id)
		cp := cur.DeepCopy()
		cp.Status.PendingInteractions = append(cp.Status.PendingInteractions, pending(id))
		meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{Type: cond, Status: metav1.ConditionTrue, Reason: "AwaitingApproval"})
		require.NoError(t, pipeline.ApplyApprovalStatusForTest(ctx, env.Client, cp, &cur), "park %s", id)
	}
	park("g1")

	// A writer resolving g1 reads the session and computes "queue empty,
	// condition False" ...
	var original spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, key, &original))
	resolved := original.DeepCopy()
	resolved.Status.PendingInteractions = nil
	meta.SetStatusCondition(&resolved.Status.Conditions, metav1.Condition{Type: cond, Status: metav1.ConditionFalse, Reason: "AllResolved"})

	// ... and g2 is parked before it writes.
	park("g2")

	err := pipeline.ApplyApprovalStatusForTest(ctx, env.Client, resolved, &original)
	require.Error(t, err, "a write computed from a superseded read must be refused by the apiserver")
	assert.True(t, apierrors.IsConflict(err), "as a conflict; got %v", err)

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, key, &got))
	require.Len(t, got.Status.PendingInteractions, 2, "nothing of the refused write landed")
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, cond), "the condition is still True")

	// Recomputed from a fresh read, the same resolution lands and keeps g2.
	redo := got.DeepCopy()
	redo.Status.PendingInteractions = redo.Status.PendingInteractions[1:]
	require.NoError(t, pipeline.ApplyApprovalStatusForTest(ctx, env.Client, redo, &got), "redo from a fresh read")
	require.NoError(t, env.Client.Get(ctx, key, &got))
	require.Len(t, got.Status.PendingInteractions, 1)
	assert.Equal(t, "g2", got.Status.PendingInteractions[0].RequestID, "g1 resolved, g2 kept")
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, cond), "g2 is still pending")
}
