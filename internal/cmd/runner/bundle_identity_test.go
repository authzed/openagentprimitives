package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// failRecorder stands in for the runner's failSession: it records the
// (reason, message) pair and returns err.
type failRecorder struct {
	calls   int
	reason  string
	message string
	err     error
}

func (f *failRecorder) fail(reason, message string) error {
	f.calls++
	f.reason, f.message = reason, message
	return f.err
}

func bundleIdentityClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme), "AddToScheme")
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// failingIdentityClient answers every AgentIdentity Get with err.
func failingIdentityClient(t *testing.T, err error) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme), "AddToScheme")
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*spiceboxv1alpha1.AgentIdentity); ok {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
}

func TestResolveBundleRuntimeIdentity(t *testing.T) {
	const ns = "default"
	class := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{AgentIdentity: "class-id"}}
	sess := &spiceboxv1alpha1.AgentSession{Spec: spiceboxv1alpha1.AgentSessionSpec{AgentIdentity: "session-id"}}
	present := func(name string) *spiceboxv1alpha1.AgentIdentity {
		return &spiceboxv1alpha1.AgentIdentity{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	}

	t.Run("the bundle's identity exists: resolved, the session is not failed", func(t *testing.T) {
		rec := &failRecorder{}
		c := bundleIdentityClient(t, present("bundle-id"))
		id, failed, err := resolveBundleRuntimeIdentity(context.Background(), c, ns, runner.RuntimeIdentity{},
			sess, class, spiceboxv1alpha1.ToolBundle{Name: "gh", AgentIdentity: "bundle-id"}, spiceboxv1alpha1.IdentityModeAgent, rec.fail)
		require.NoError(t, err)
		assert.False(t, failed)
		assert.Equal(t, 0, rec.calls, "failSession must not be called")
		assert.Equal(t, "AgentIdentity bundle-id", id.Label)
	})

	t.Run("a bundle inherits from the session: the session's identity is read, not the class's", func(t *testing.T) {
		rec := &failRecorder{}
		c := bundleIdentityClient(t, present("session-id"))
		id, failed, err := resolveBundleRuntimeIdentity(context.Background(), c, ns, runner.RuntimeIdentity{},
			sess, class, spiceboxv1alpha1.ToolBundle{Name: "gh"}, spiceboxv1alpha1.IdentityModeAgent, rec.fail)
		require.NoError(t, err)
		assert.False(t, failed)
		assert.Equal(t, "AgentIdentity session-id", id.Label)
	})

	t.Run("the bundle's identity does not exist: the session is failed with BundleIdentityResolutionFailed, no error", func(t *testing.T) {
		rec := &failRecorder{}
		c := bundleIdentityClient(t)
		_, failed, err := resolveBundleRuntimeIdentity(context.Background(), c, ns, runner.RuntimeIdentity{},
			sess, class, spiceboxv1alpha1.ToolBundle{Name: "gh", AgentIdentity: "missing-id"}, spiceboxv1alpha1.IdentityModeAgent, rec.fail)
		require.NoError(t, err, "a failed session is reported through failSession, not as an error that restarts the pod")
		assert.True(t, failed, "the caller must stop")
		assert.Equal(t, 1, rec.calls)
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBundleIdentityResolutionFailed, rec.reason)
		assert.Contains(t, rec.message, `"gh"`, "the message names the bundle")
		assert.Contains(t, rec.message, "missing-id", "the message names the identity")
		assert.Equal(t, 1, strings.Count(rec.message, `"gh"`), "the message names the bundle once")
	})

	t.Run("the runner may not read the bundle's identity: the session is failed with BundleIdentityResolutionFailed", func(t *testing.T) {
		rec := &failRecorder{}
		c := failingIdentityClient(t, apierrors.NewForbidden(spiceboxv1alpha1.SchemeGroupVersion.WithResource("agentidentities").GroupResource(), "bundle-id", errors.New("no grant")))
		_, failed, err := resolveBundleRuntimeIdentity(context.Background(), c, ns, runner.RuntimeIdentity{},
			sess, class, spiceboxv1alpha1.ToolBundle{Name: "gh", AgentIdentity: "bundle-id"}, spiceboxv1alpha1.IdentityModeAgent, rec.fail)
		require.NoError(t, err)
		assert.True(t, failed)
		assert.Equal(t, 1, rec.calls)
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBundleIdentityResolutionFailed, rec.reason)
	})

	transient := []struct {
		name string
		err  error
	}{
		{name: "503", err: apierrors.NewServiceUnavailable("apiserver restarting")},
		{name: "429", err: apierrors.NewTooManyRequests("slow down", 1)},
		{name: "timeout", err: apierrors.NewTimeoutError("read timed out", 1)},
		{name: "cancelled context", err: context.Canceled},
	}
	for _, tc := range transient {
		t.Run("a transient "+tc.name+" reading the bundle's identity: the error is returned, the session is NOT failed", func(t *testing.T) {
			rec := &failRecorder{}
			c := failingIdentityClient(t, tc.err)
			_, failed, err := resolveBundleRuntimeIdentity(context.Background(), c, ns, runner.RuntimeIdentity{},
				sess, class, spiceboxv1alpha1.ToolBundle{Name: "gh", AgentIdentity: "bundle-id"}, spiceboxv1alpha1.IdentityModeAgent, rec.fail)
			require.Error(t, err, "the runner must exit non-zero so its pod restarts and retries")
			assert.False(t, failed)
			assert.Equal(t, 0, rec.calls, "a transient error must not fail the session")
		})
	}

	t.Run("failing the session itself errors: that error is returned", func(t *testing.T) {
		rec := &failRecorder{err: errors.New("status write refused")}
		c := bundleIdentityClient(t)
		_, failed, err := resolveBundleRuntimeIdentity(context.Background(), c, ns, runner.RuntimeIdentity{},
			sess, class, spiceboxv1alpha1.ToolBundle{Name: "gh", AgentIdentity: "missing-id"}, spiceboxv1alpha1.IdentityModeAgent, rec.fail)
		require.ErrorContains(t, err, "status write refused")
		assert.False(t, failed)
	})
}
