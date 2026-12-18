//go:build integration

// Integration tests for how a failed sidecar setup step treats the session: a
// transient apiserver error under a session whose runner has started is
// retried, while the same error before the runner starts, or a non-transient
// one at any time, still fails the session.
package agentsession_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/web/secretoutsrv"
)

// namedObjectFailingClient fails every Get, Create and Update of the one
// object named name with err, standing in for an apiserver that cannot serve
// it. Everything else goes to the real client.
type namedObjectFailingClient struct {
	client.Client
	name string
	err  error
}

func (c namedObjectFailingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Name == c.name {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c namedObjectFailingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetName() == c.name {
		return c.err
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c namedObjectFailingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if obj.GetName() == c.name {
		return c.err
	}
	return c.Client.Update(ctx, obj, opts...)
}

// seedRunnerStarted marks the session as one whose runner has already run,
// which is what podAlreadyStarted reads.
func seedRunnerStarted(t *testing.T, ctx context.Context, env *testenv.Env, name string) {
	t.Helper()
	var live spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &live))
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type:   string(spiceboxv1alpha1.AgentSessionConditionRunnerReady),
		Status: metav1.ConditionTrue,
		Reason: "RunnerReady",
	})
	require.NoError(t, env.Client.Status().Update(ctx, &live), "seed RunnerReady")
}

func TestReconcileSidecar_SetupErrorUnderRunningSession(t *testing.T) {
	serviceUnavailable := apierrors.NewServiceUnavailable("apiserver blip")
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "x", assert.AnError)

	cases := []struct {
		name        string
		separatePod bool
		running     bool
		err         error
		wantFailed  bool
	}{
		{
			name:        "separate-pod sidecar, runner started, transient pod error: retried, session keeps serving",
			separatePod: true, running: true, err: serviceUnavailable, wantFailed: false,
		},
		{
			name:        "separate-pod sidecar, runner not started, transient pod error: session fails with the cause",
			separatePod: true, running: false, err: serviceUnavailable, wantFailed: true,
		},
		{
			name:        "separate-pod sidecar, runner started, non-transient pod error: session fails",
			separatePod: true, running: true, err: forbidden, wantFailed: true,
		},
		{
			name:        "in-pod sidecar, runner started, transient cred Secret error: retried, session keeps serving",
			separatePod: false, running: true, err: serviceUnavailable, wantFailed: false,
		},
		{
			name:        "in-pod sidecar, runner not started, transient cred Secret error: session fails with the cause",
			separatePod: false, running: false, err: serviceUnavailable, wantFailed: true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.Shared(t)
			ctx := context.Background()
			r := newReconciler(t, env)

			suffix := string(rune('a' + i))
			box := "blip-box-" + suffix
			className := "ac-sidecar-blip-" + suffix
			sessName := "s-sidecar-blip-" + suffix

			var tb *spiceboxv1alpha1.SidecarToolbox
			if tc.separatePod {
				tb = sidecarToolboxWithSecretInputs(t, box, "KUBECONFIG", "file:/root/.kube/config", "kubeconfig")
			} else {
				tb = sidecarToolbox(t, box, "", "")
			}
			require.NoError(t, env.Client.Create(ctx, tb), "create SidecarToolbox")
			ac := classWithSidecars(className, spiceboxv1alpha1.AgentClassSidecarToolboxRef{Name: box, Ref: box})
			require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
			markValid(t, env, ac)

			sess := validSession(sessName, className)
			require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
			if tc.separatePod {
				require.NoError(t, env.Client.Create(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secretoutsrv.SecretOutputSecretName(sessName), Namespace: "default"},
					Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig-value")},
				}), "create per-session secret-output Secret")
			}
			if tc.running {
				seedRunnerStarted(t, ctx, env, sessName)
			}

			target := "agentsession-" + sessName + "-toolbox-" + box
			if tc.separatePod {
				target = agentsession.SidecarPodName(sess, box)
			}
			r.Client = namedObjectFailingClient{Client: env.Client, name: target, err: tc.err}

			var lastErr error
			for range 4 {
				_, lastErr = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
			}

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &got))
			if !tc.wantFailed {
				require.Error(t, lastErr, "the transient error is returned so controller-runtime retries")
				assert.Contains(t, lastErr.Error(), "apiserver blip")
				assert.Contains(t, lastErr.Error(), box, "the retried error names the sidecar")
				assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
					"a running session is not failed by a transient sidecar error")
				assert.Empty(t, got.Status.FailureReason)
				return
			}
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the session fails")
			assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionSidecarBootFailed, got.Status.FailureReason)
			cond := meta.FindStatusCondition(got.Status.Conditions, string(spiceboxv1alpha1.AgentSessionConditionFailed))
			require.NotNil(t, cond, "the failure surfaces on the Failed condition")
			assert.Contains(t, cond.Message, box, "the failure names the sidecar")
		})
	}
}
