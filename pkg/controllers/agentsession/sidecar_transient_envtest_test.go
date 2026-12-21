//go:build integration

// Integration tests for how a failed sidecar setup step treats the session: a
// transient apiserver error under a session whose runner has started is
// retried — surfaced on the SidecarSetupRetrying condition, without holding
// back the rest of the reconcile, and only up to a cap — while the same error
// before the runner starts, or a non-transient one at any time, still fails
// the session.
package agentsession_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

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
	"github.com/authzed/openagentprimitives/pkg/platform/identity/sensitive"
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

// sidecarBlipFixture creates a SidecarToolbox, an AgentClass using it and a
// session, and returns the session and the name of the object whose writes
// the sidecar setup step makes (the in-pod sidecar's credential Secret, or the
// separate sidecar pod), for a namedObjectFailingClient to fail.
func sidecarBlipFixture(t *testing.T, ctx context.Context, env *testenv.Env, suffix string, separatePod, running bool) (*spiceboxv1alpha1.AgentSession, string, string) {
	t.Helper()
	box := "blip-box-" + suffix
	className := "ac-sidecar-blip-" + suffix
	sessName := "s-sidecar-blip-" + suffix

	var tb *spiceboxv1alpha1.SidecarToolbox
	if separatePod {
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
	if separatePod {
		require.NoError(t, env.Client.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretoutsrv.SecretOutputSecretName(sessName), Namespace: "default"},
			Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig-value")},
		}), "create per-session secret-output Secret")
	}
	if running {
		seedRunnerStarted(t, ctx, env, sessName)
	}

	target := "agentsession-" + sessName + "-toolbox-" + box
	if separatePod {
		target = agentsession.SidecarPodName(sess, box)
	}
	return sess, box, target
}

// reconcileSessionN runs n passes and returns the last pass's error.
func reconcileSessionN(ctx context.Context, r *agentsession.Reconciler, sess *spiceboxv1alpha1.AgentSession, n int) error {
	var lastErr error
	for range n {
		_, lastErr = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	}
	return lastErr
}

func getBlipSession(t *testing.T, ctx context.Context, env *testenv.Env, sess *spiceboxv1alpha1.AgentSession) spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &got))
	return got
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
		// wantMsg is the cause the Failed message (or, when retried, the
		// returned error and the SidecarSetupRetrying message) must keep.
		wantMsg string
	}{
		{
			name:        "separate-pod sidecar, runner started, transient pod error: retried, session keeps serving",
			separatePod: true, running: true, err: serviceUnavailable, wantFailed: false, wantMsg: "apiserver blip",
		},
		{
			name:        "separate-pod sidecar, runner not started, transient pod error: session fails with the cause",
			separatePod: true, running: false, err: serviceUnavailable, wantFailed: true, wantMsg: "apiserver blip",
		},
		{
			name:        "separate-pod sidecar, runner started, non-transient pod error: session fails with the cause",
			separatePod: true, running: true, err: forbidden, wantFailed: true, wantMsg: "is forbidden",
		},
		{
			name:        "in-pod sidecar, runner started, transient cred Secret error: retried, session keeps serving",
			separatePod: false, running: true, err: serviceUnavailable, wantFailed: false, wantMsg: "apiserver blip",
		},
		{
			name:        "in-pod sidecar, runner not started, transient cred Secret error: session fails with the cause",
			separatePod: false, running: false, err: serviceUnavailable, wantFailed: true, wantMsg: "apiserver blip",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.Shared(t)
			ctx := context.Background()
			r := newReconciler(t, env)

			sess, box, target := sidecarBlipFixture(t, ctx, env, string(rune('a'+i)), tc.separatePod, tc.running)
			r.Client = namedObjectFailingClient{Client: env.Client, name: target, err: tc.err}

			lastErr := reconcileSessionN(ctx, r, sess, 4)
			got := getBlipSession(t, ctx, env, sess)
			retrying := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
			if tc.wantFailed {
				assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the session fails")
				assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionSidecarBootFailed, got.Status.FailureReason)
				cond := meta.FindStatusCondition(got.Status.Conditions, string(spiceboxv1alpha1.AgentSessionConditionFailed))
				require.NotNil(t, cond, "the failure surfaces on the Failed condition")
				assert.Contains(t, cond.Message, box, "the failure names the sidecar")
				assert.Contains(t, cond.Message, tc.wantMsg, "the Failed message keeps the cause")
				assert.Nil(t, retrying, "a step that is not retried never sets SidecarSetupRetrying")
				return
			}

			require.Error(t, lastErr, "the transient error is returned so controller-runtime retries")
			assert.Contains(t, lastErr.Error(), tc.wantMsg)
			assert.Contains(t, lastErr.Error(), box, "the retried error names the sidecar")
			assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
				"a running session is not failed by a transient sidecar error")
			assert.Empty(t, got.Status.FailureReason)
			require.NotNil(t, retrying, "the retry surfaces on SidecarSetupRetrying")
			assert.Equal(t, metav1.ConditionTrue, retrying.Status)
			assert.Equal(t, spiceboxv1alpha1.ReasonSidecarSetupTransientError, retrying.Reason)
			assert.Contains(t, retrying.Message, box, "the condition names the sidecar")
			assert.Contains(t, retrying.Message, tc.wantMsg, "the condition carries the error")

			// Recovery: once the error clears, the next pass succeeds, the
			// session is still serving and the condition is cleared.
			r.Client = env.Client
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
			require.NoError(t, err, "the pass after the error clears succeeds")
			got = getBlipSession(t, ctx, env, sess)
			assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the session is not failed after recovering")
			assert.Empty(t, got.Status.FailureReason)
			retrying = meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
			require.NotNil(t, retrying)
			assert.Equal(t, metav1.ConditionFalse, retrying.Status, "the condition is cleared on recovery")
			assert.Equal(t, spiceboxv1alpha1.ReasonSidecarSetupRecovered, retrying.Reason)
		})
	}
}

// TestReconcileSidecar_TransientRetryStillDetectsRunnerCrash: a sidecar step
// being retried does not hold back the rest of the reconcile, so a runner that
// crash-loops past maxRunnerRestarts still ends the session Failed/RunnerCrash.
func TestReconcileSidecar_TransientRetryStillDetectsRunnerCrash(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)

	sess, _, target := sidecarBlipFixture(t, ctx, env, "crash", false, true)
	r.Client = namedObjectFailingClient{Client: env.Client, name: target, err: apierrors.NewServiceUnavailable("apiserver blip")}
	require.Error(t, reconcileSessionN(ctx, r, sess, 4), "the sidecar step is being retried")

	var pod corev1.Pod
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: agentsession.RunnerPodName(sess)}, &pod),
		"the runner pod is still reconciled while the sidecar step is retried")
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentsession.RunnerContainerName, RestartCount: 5}}
	require.NoError(t, env.Client.Status().Update(ctx, &pod), "mark the runner crash-looping")

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	assert.NoError(t, err, "a session that failed this pass has nothing left to retry")
	got := getBlipSession(t, ctx, env, sess)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionRunnerCrash, got.Status.FailureReason)
}

// TestReconcileSidecar_TransientRetryPastCapFailsSession: a transient error
// that lasts past the cap, measured from when the condition went True, fails
// the session with the same reason and message as a pre-start failure.
func TestReconcileSidecar_TransientRetryPastCapFailsSession(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)

	sess, box, target := sidecarBlipFixture(t, ctx, env, "cap", false, true)
	r.Client = namedObjectFailingClient{Client: env.Client, name: target, err: apierrors.NewServiceUnavailable("apiserver blip")}

	t0 := time.Now().Truncate(time.Second)
	clock := t0
	r.Now = func() time.Time { return clock }
	require.Error(t, reconcileSessionN(ctx, r, sess, 2), "retried at first")
	got := getBlipSession(t, ctx, env, sess)
	retrying := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
	require.NotNil(t, retrying)
	assert.True(t, retrying.LastTransitionTime.Time.Equal(t0), "lastTransitionTime marks when retrying began")

	clock = t0.Add(9 * time.Minute)
	require.Error(t, reconcileSessionN(ctx, r, sess, 1), "still retried inside the cap")
	got = getBlipSession(t, ctx, env, sess)
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "inside the cap the session keeps serving")
	retrying = meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
	require.NotNil(t, retrying)
	assert.True(t, retrying.LastTransitionTime.Time.Equal(t0), "a repeated failure keeps lastTransitionTime")

	clock = t0.Add(11 * time.Minute)
	assert.NoError(t, reconcileSessionN(ctx, r, sess, 1), "the pass that fails the session persists it and ends cleanly")
	got = getBlipSession(t, ctx, env, sess)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "past the cap the session fails")
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionSidecarBootFailed, got.Status.FailureReason)
	cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, box, "the failure names the sidecar")
	assert.Contains(t, cond.Message, "apiserver blip", "the Failed message keeps the cause")
}

// switchableAppMinter is a GitHub App minter whose mint either succeeds or
// fails with err, switchable between passes.
type switchableAppMinter struct {
	mu  sync.Mutex
	err error
}

func (m *switchableAppMinter) set(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

func (m *switchableAppMinter) Mint(context.Context, string, []byte, string) (sensitive.SensitiveValue, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return sensitive.SensitiveValue{}, time.Time{}, m.err
	}
	return sensitive.NewSensitiveValue([]byte("minted-installation-token")), time.Now().Add(time.Hour), nil
}

// switchableTokenChecker answers every use_token check with allowed/err,
// switchable between passes, and counts the checks.
type switchableTokenChecker struct {
	mu      sync.Mutex
	allowed bool
	err     error
	calls   int
}

func (c *switchableTokenChecker) set(allowed bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allowed, c.err, c.calls = allowed, err, 0
}

func (c *switchableTokenChecker) CheckUseToken(context.Context, string, string, string, string, bool) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.allowed, c.err
}

func (c *switchableTokenChecker) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// TestReconcileSidecar_TimedOutMintRechecksHeldCredential: on a running
// session whose sidecar credential mint times out, the retry does not suspend
// the use_token check — it runs on the credential the sidecar already holds.
// A revoked grant fails the session at once, the way a deny of a freshly
// minted value does; a check that itself errors keeps the retry, under the
// same cap. (A GitHub App credential stands in for any minted kind: a
// federated one is rejected on a real AgentIdentity.)
func TestReconcileSidecar_TimedOutMintRechecksHeldCredential(t *testing.T) {
	mintTimeout := fmt.Errorf("token endpoint: %w", context.DeadlineExceeded)

	cases := []struct {
		name       string
		allowed    bool
		checkErr   error
		wantFailed bool
		wantReason string
		wantMsg    string
	}{
		{
			name:       "grant revoked during the timeout: session fails at once with the revocation",
			allowed:    false,
			wantFailed: true,
			wantReason: spiceboxv1alpha1.ReasonAgentSessionSidecarBootFailed,
			wantMsg:    "has been revoked",
		},
		{
			name:    "grant still allows the held credential: retried, session keeps serving",
			allowed: true,
			wantMsg: "deadline exceeded",
		},
		{
			name:     "recheck errors too: retried under the cap, both causes kept",
			checkErr: assert.AnError,
			wantMsg:  assert.AnError.Error(),
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.Shared(t)
			ctx := context.Background()
			suffix := string(rune('a' + i))
			box := "app-box-" + suffix
			sessName := "s-app-recheck-" + suffix

			appSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "app-material-" + suffix, Namespace: "default"},
				Data: map[string][]byte{
					"app-id":          []byte("1"),
					"private-key":     []byte("pem"),
					"installation-id": []byte("2"),
				},
			}
			require.NoError(t, env.Client.Create(ctx, appSecret), "create GitHub App Secret")
			ai := &spiceboxv1alpha1.AgentIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: "ai-app-" + suffix, Namespace: "default"},
				Spec: spiceboxv1alpha1.AgentIdentitySpec{
					Credentials: []spiceboxv1alpha1.AgentCredential{{
						Name:      box + "-creds",
						Type:      "githubApp",
						GitHubApp: &spiceboxv1alpha1.GitHubAppCredentialSource{SecretRef: spiceboxv1alpha1.SecretRef{Name: appSecret.Name}},
					}},
				},
			}
			require.NoError(t, env.Client.Create(ctx, ai), "create AgentIdentity")
			require.NoError(t, env.Client.Create(ctx, sidecarToolbox(t, box, "github-app", "GITHUB_TOKEN")), "create SidecarToolbox")
			ac := classWithSidecars("ac-app-recheck-"+suffix, spiceboxv1alpha1.AgentClassSidecarToolboxRef{Name: box, Ref: box})
			ac.Spec.AgentIdentity = ai.Name
			require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
			markValid(t, env, ac)
			sess := validSession(sessName, ac.Name)
			require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")

			minter := &switchableAppMinter{}
			checker := &switchableTokenChecker{allowed: true}
			r := newReconciler(t, env)
			r.GitHubApp = minter
			r.TokenChecker = checker

			// The sidecar is handed a credential while the grant allows it.
			reconcileToWork(t, ctx, r, sessName)
			var held corev1.Secret
			require.NoError(t, env.Client.Get(ctx,
				types.NamespacedName{Namespace: "default", Name: "agentsession-" + sessName + "-toolbox-" + box}, &held))
			require.Equal(t, "minted-installation-token", string(held.Data["GITHUB_TOKEN"]), "the sidecar holds the minted credential")
			seedRunnerStarted(t, ctx, env, sessName)

			// The issuer then times out, and the grant changes.
			minter.set(mintTimeout)
			checker.set(tc.allowed, tc.checkErr)
			lastErr := reconcileSessionN(ctx, r, sess, 2)

			got := getBlipSession(t, ctx, env, sess)
			assert.Positive(t, checker.callCount(), "the held credential is rechecked while the mint is retried")
			if tc.wantFailed {
				assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "a revoked grant fails the session")
				assert.Equal(t, tc.wantReason, got.Status.FailureReason)
				cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
				require.NotNil(t, cond)
				assert.Contains(t, cond.Message, box, "the failure names the sidecar")
				assert.Contains(t, cond.Message, tc.wantMsg)
				return
			}
			require.Error(t, lastErr, "the timed-out mint is returned for a backed-off retry")
			assert.Contains(t, lastErr.Error(), "deadline exceeded", "the retried error keeps the mint's cause")
			assert.Contains(t, lastErr.Error(), tc.wantMsg)
			assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the session keeps serving")
			retrying := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
			require.NotNil(t, retrying)
			assert.Equal(t, metav1.ConditionTrue, retrying.Status)
		})
	}
}
