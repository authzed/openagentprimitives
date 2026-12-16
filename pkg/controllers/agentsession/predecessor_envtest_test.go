//go:build integration

package agentsession_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// A session created right after one of the same name was deleted can find that
// session's Secret or runner Pod still there, because garbage collection runs
// after the deleted object is gone. It must wait for them rather than adopt
// them. envtest runs no garbage collector and no kubelet, so the leftovers stay
// until the test removes them, which makes the window as wide as it can be.
func TestRecreatedSessionWaitsForPredecessorsObjects(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		// leftover picks the predecessor's object that outlives it.
		leftover func(sess *spiceboxv1alpha1.AgentSession) client.Object
		// collected picks the object garbage collection already removed.
		collected func(sess *spiceboxv1alpha1.AgentSession) client.Object
	}{
		{name: "gc-secret", leftover: sessionSecret, collected: runnerPod},
		{name: "gc-pod", leftover: runnerPod, collected: sessionSecret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.Shared(t)
			r := newReconciler(t, env)
			ac := validClass(tc.name + "-ac")
			require.NoError(t, env.Client.Create(ctx, ac))
			markValid(t, env, ac)
			first := validSession(tc.name, ac.Name)
			require.NoError(t, env.Client.Create(ctx, first))
			reconcileToWork(t, ctx, r, tc.name)
			oldSecret, oldPod := sessionSecret(first), runnerPod(first)
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(oldSecret), oldSecret))
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(oldPod), oldPod))
			oldToken := oldSecret.(*corev1.Secret).Data["token"]

			// Drop the finalizer by hand: the finalizer stops the runner Pod,
			// which a real kubelet would only finish terminating later.
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(first), first))
			first.Finalizers = nil
			require.NoError(t, env.Client.Update(ctx, first))
			require.NoError(t, client.IgnoreNotFound(env.Client.Delete(ctx, first)))
			require.NoError(t, env.Client.Delete(ctx, tc.collected(first), client.GracePeriodSeconds(0)))

			second := validSession(tc.name, ac.Name)
			require.NoError(t, env.Client.Create(ctx, second))
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(second)}
			var res ctrl.Result
			for range 6 {
				var err error
				res, err = r.Reconcile(ctx, req)
				require.NoError(t, err)
			}
			assert.Positive(t, res.RequeueAfter, "a session waiting on leftovers must look again by itself")
			require.NoError(t, env.Client.Get(ctx, req.NamespacedName, second))
			assert.Empty(t, second.Status.RunnerPodName, "the predecessor's Pod is not this session's runner")

			require.NoError(t, env.Client.Delete(ctx, tc.leftover(first), client.GracePeriodSeconds(0)))
			reconcileToWork(t, ctx, r, tc.name)
			for _, obj := range []client.Object{sessionSecret(second), runnerPod(second)} {
				require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj))
				require.Len(t, obj.GetOwnerReferences(), 1)
				assert.Equal(t, second.UID, obj.GetOwnerReferences()[0].UID, "%T belongs to the new session", obj)
				if sec, ok := obj.(*corev1.Secret); ok {
					assert.NotEqual(t, oldToken, sec.Data["token"])
				}
			}
		})
	}
}

func sessionSecret(sess *spiceboxv1alpha1.AgentSession) client.Object {
	s := &corev1.Secret{}
	s.Namespace, s.Name = sess.Namespace, agentsession.MemoryTokenSecretName(sess)
	return s
}

func runnerPod(sess *spiceboxv1alpha1.AgentSession) client.Object {
	p := &corev1.Pod{}
	p.Namespace, p.Name = sess.Namespace, agentsession.RunnerPodName(sess)
	return p
}
