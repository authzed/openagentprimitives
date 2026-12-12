//go:build integration

// Rollback against a real apiserver and the real PublicEndpoint controller.
//
// The unit tests for Rollback run on a fake client, which has no controller and
// enforces no UID precondition, so everything the controller does to the two
// objects between Apply and Rollback is something those tests have to imitate.
// An imitation only covers what its author knew about: a rollback that pinned
// the credential Secret's resourceVersion passed every one of them and was
// refused on every real cluster, because the controller ADOPTS that Secret on
// its first reconcile and nobody had imitated that.
//
// This test imitates nothing. The controller adds its finalizer, adopts the
// Secret, tries the tunnel and records the provider's refusal; then Rollback
// has to remove both objects from a cluster that did all of that to them.
package publicendpoint

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/adoptguard"
	"github.com/authzed/openagentprimitives/pkg/controllers/publicendpoint"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	"github.com/authzed/openagentprimitives/pkg/web/localtunnel"
	"github.com/authzed/openagentprimitives/pkg/web/localtunnel/registry"
	"github.com/authzed/openagentprimitives/pkg/web/localtunnel/stub"
)

// providerRefusal is what the stand-in tunnel provider answers every Start
// with: the provider turning the credential down, which is the failed install
// this rollback exists for.
const providerRefusal = "fixture provider refusal"

// registerRefusingProvider registers the stand-in provider at most once per
// process. The registry panics on a duplicate name and has no way to take one
// back, and it should not grow one for a test, so a second test using it — or
// this one under -count=2 — reuses the registration. The stand-in is the same
// every time, so there is nothing to reset between uses.
var registerRefusingProvider = sync.OnceFunc(func() {
	registry.Register(tunnelProviderNgrok, func(registry.Options) localtunnel.Tunnel {
		return &stub.Tunnel{StartErr: errors.New(providerRefusal)}
	})
})

// startEndpointController runs the real PublicEndpoint reconciler against env,
// with the provider the CLI names on the CR resolved to one that refuses.
//
// The provider is registered under the production name because the controller
// resolves spec.provider through the registry BEFORE it reads the credential:
// an unregistered name stops at UnknownProvider and the Secret is never
// adopted, which is the write this test is here to have happen. This binary
// does not link the real provider, so the name is free.
func startEndpointController(t *testing.T, env *testenv.Env) {
	t.Helper()
	registerRefusingProvider()

	mgr, err := ctrl.NewManager(env.Cfg, ctrl.Options{
		Scheme:         env.Scheme,
		Metrics:        metricsserver.Options{BindAddress: "0"},
		Controller:     ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
		LeaderElection: false,
	})
	require.NoError(t, err, "ctrl.NewManager")
	// The live reader on both sides of the guard: no Secret informer is
	// started, and adoption is still what makes the read succeed.
	reader := mgr.GetAPIReader()
	require.NoError(t, (&publicendpoint.Reconciler{
		SecretReader: adoptguard.NewSecretReader(reader, reader, adoptguard.Warn,
			func(types.NamespacedName) bool { return false }),
		ClusterKind: cloud.MustFor(cloud.KeyDesktop),
	}).SetupWithManager(mgr), "publicendpoint.SetupWithManager")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		if err := mgr.Start(ctx); err != nil {
			t.Logf("manager stopped: %v", err)
		}
	}()
	require.True(t, mgr.GetCache().WaitForCacheSync(ctx), "cache sync")
}

// eventually polls fn until it reports done, failing with what it last saw.
func eventually(t *testing.T, timeout time.Duration, what string, fn func() (done bool, saw string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var saw string
	for time.Now().Before(deadline) {
		var done bool
		if done, saw = fn(); done {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.Failf(t, "condition not reached", "%s within %s; last saw: %s", what, timeout, saw)
}

func TestRollbackRemovesWhatTheRealControllerHasAdoptedAndFinalized(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	c := env.Client

	require.NoError(t, client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: cloud.WebdServiceNamespace},
	})))
	require.NoError(t, c.Create(ctx, externalURLConfigMap(demoDesktopURL)))
	startEndpointController(t, env)

	endpointKey := types.NamespacedName{Name: WebdName}
	secretKey := types.NamespacedName{Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret}

	t.Setenv(ngrokAuthTokenEnv, "fixture-refused-token")
	planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.NoError(t, err)
	// Long enough for the controller to finalize, adopt, try the tunnel and
	// record the refusal; the wait cannot end sooner, since nothing goes Ready.
	receipt, err := planned.Apply(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), 10*time.Second)
	require.Error(t, err, "the provider refuses, so the endpoint never publishes a URL")
	assert.Contains(t, err.Error(), v1alpha1.ReasonPublicEndpointTunnelFailed)
	assert.Contains(t, err.Error(), providerRefusal)

	// The preconditions that make this test mean something: both objects now
	// carry the controller's writes.
	eventually(t, 30*time.Second, "the controller adopts the credential Secret", func() (bool, string) {
		var sec corev1.Secret
		if err := c.Get(ctx, secretKey, &sec); err != nil {
			return false, err.Error()
		}
		_, adopted := sec.Labels[adoptguard.AdoptedLabel]
		return adopted, "labels " + metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: sec.Labels})
	})
	var pe v1alpha1.PublicEndpoint
	require.NoError(t, c.Get(ctx, endpointKey, &pe))
	require.NotEmpty(t, pe.Finalizers, "the controller holds a finalizer on the endpoint")
	require.Equal(t, v1alpha1.PublicEndpointPhaseFailed, pe.Status.Phase, "and has written the refusal to its status")

	require.NoError(t, receipt.Rollback(ctx, c),
		"neither the adoption nor the status writes may refuse the rollback")

	assert.True(t, apierrors.IsNotFound(c.Get(ctx, secretKey, &corev1.Secret{})),
		"the credential the provider refused must not stay to be preferred over a corrected one")
	eventually(t, 30*time.Second, "the controller finalizes the deleted endpoint", func() (bool, string) {
		err := c.Get(ctx, endpointKey, &v1alpha1.PublicEndpoint{})
		if err == nil {
			return false, "the endpoint is still on the cluster"
		}
		return apierrors.IsNotFound(err), err.Error()
	})
}
