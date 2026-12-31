//go:build integration

package agentsession_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
)

// reusedNameReconciler is newReconciler with a transcript store to read.
func reusedNameReconciler(t *testing.T, env *testenv.Env) (*agentsession.Reconciler, memory.Memory) {
	t.Helper()
	r := newReconciler(t, env)
	mem := memory.NewLocal(inmem.NewBackend())
	r.Transcripts = mem
	return r, mem
}

// recordTurns writes turns with the given roles under the session name, as a
// runner (user, assistant) or a creator queueing a message (inbox) would.
func recordTurns(ctx context.Context, t *testing.T, mem memory.Memory, name string, roles ...string) {
	t.Helper()
	a := turn.NewAppender(mem, memory.Scope{Kind: "session", ID: "default/" + name})
	for i, role := range roles {
		require.NoError(t, a.Append(ctx, memory.Turn{
			Index: i, Role: role, CreatedAt: time.Unix(int64(i), 0),
			Content: []memory.ContentBlock{{Type: "text", Text: role + " text"}},
		}))
	}
}

func failedCondition(s *spiceboxv1alpha1.AgentSession) *metav1.Condition {
	return meta.FindStatusCondition(s.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
}

// A session deleted after it had a conversation leaves its transcript behind,
// keyed by name. One created afterwards under that name must be refused with a
// reason, not started onto the old conversation, and refused once: the next
// reconcile goes on to add the finalizer and starts nothing.
func TestReconcile_RefusesANameWhoseDeletedSessionHadAConversation(t *testing.T) {
	env := testenv.Shared(t)
	ctx := memory.WithSystemApproval(context.Background(), "test")
	r, mem := reusedNameReconciler(t, env)

	ac := validClass("ac-reused-name")
	require.NoError(t, env.Client.Create(ctx, ac))
	markValid(t, env, ac)

	first := validSession("sess-reused-name", "ac-reused-name")
	require.NoError(t, env.Client.Create(ctx, first))
	key := client.ObjectKeyFromObject(first)
	for range 4 {
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	}
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, key, &got))
	require.Nil(t, failedCondition(&got), "fixture sanity: the first session under the name starts")
	recordTurns(ctx, t, mem, first.Name, "user", "assistant") // its runner's conversation

	require.NoError(t, env.Client.Delete(ctx, &got))
	require.Eventually(t, func() bool {
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		return apierrors.IsNotFound(env.Client.Get(ctx, key, &spiceboxv1alpha1.AgentSession{}))
	}, 30*time.Second, 50*time.Millisecond, "the finalizer must let the deleted session go")

	second := validSession("sess-reused-name", "ac-reused-name")
	require.NoError(t, env.Client.Create(ctx, second))
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)

	require.NoError(t, env.Client.Get(ctx, key, &got))
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionNameReused, got.Status.FailureReason)
	if c := failedCondition(&got); assert.NotNil(t, c, "the refusal is on the Failed condition") {
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionNameReused, c.Reason)
		assert.Contains(t, c.Message, `a deleted session named "sess-reused-name" already had a conversation`)
		assert.Contains(t, c.Message, "a name not used before", "the message says what to do instead")
	}
	assert.NotContains(t, got.Finalizers, spiceboxv1alpha1.FinalizerAgentSession, "refused before the finalizer is added")

	for range 3 {
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}
	require.NoError(t, env.Client.Get(ctx, key, &got))
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the refusal is final")
	assert.Contains(t, got.Finalizers, spiceboxv1alpha1.FinalizerAgentSession, "a refused session is then admitted like any other, so it can be deleted")
	assert.Empty(t, got.Status.RunnerPodName, "no runner is started for a refused session")
}

// Only a conversation refuses a name. A queued first message, or a child the
// operator created with its parent's history copied in, does not.
func TestReconcile_ReusedNameRefusal_WhatCounts(t *testing.T) {
	env := testenv.Shared(t)
	ctx := memory.WithSystemApproval(context.Background(), "test")

	ac := validClass("ac-reused-name-cases")
	require.NoError(t, env.Client.Create(ctx, ac))
	markValid(t, env, ac)

	cases := []struct {
		name        string
		session     string
		roles       []string
		operatorKid bool
		refused     bool
	}{
		{name: "nothing recorded under the name: started", session: "reused-none"},
		{name: "only inbox turns, a queued first message: started", session: "reused-inbox", roles: []string{"inbox", "inbox"}},
		{name: "a user turn: refused", session: "reused-user", roles: []string{"user"}, refused: true},
		{name: "a conversation behind a queued message: refused", session: "reused-mixed", roles: []string{"inbox", "user", "assistant"}, refused: true},
		{name: "an operator-created child with copied history: started", session: "reused-child", roles: []string{"user", "assistant"}, operatorKid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, mem := reusedNameReconciler(t, env)
			recordTurns(ctx, t, mem, tc.session, tc.roles...)
			sess := validSession(tc.session, "ac-reused-name-cases")
			if tc.operatorKid {
				sess.Annotations = map[string]string{spiceboxv1alpha1.AnnotationOperatorCreatedBy: "AgentSession/parent-uid"}
			}
			require.NoError(t, env.Client.Create(ctx, sess))
			key := client.ObjectKeyFromObject(sess)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, env.Client.Get(ctx, key, &got))
			if tc.refused {
				assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionNameReused, got.Status.FailureReason)
				assert.NotContains(t, got.Finalizers, spiceboxv1alpha1.FinalizerAgentSession)
			} else {
				assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
				assert.Contains(t, got.Finalizers, spiceboxv1alpha1.FinalizerAgentSession, "admitted: the finalizer is added")
			}
		})
	}
}
