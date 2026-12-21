package desktopvm

import (
	"context"
	"errors"
	"os"
	"testing"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fake API assigns create identities, as a real API server does. ResourceVersion
// conflict semantics require envtest; these tests exercise bootstrap decisions.
type bootstrapAPI struct {
	failUpdate bool
	client.Client
	failRead   bool
	creates    int
	failCreate int
}

func (c *bootstrapAPI) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	c.creates++
	if c.creates == c.failCreate {
		return errors.New("injected create failure")
	}
	o.SetUID(types.UID("uid-" + o.GetName()))
	o.SetGeneration(1)
	return c.Client.Create(ctx, o, opts...)
}
func (c *bootstrapAPI) Get(ctx context.Context, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if c.failRead {
		return errors.New("injected unavailable API")
	}
	return c.Client.Get(ctx, k, o, opts...)
}
func bootstrapFixture(t *testing.T) (*Bootstrap, *bootstrapAPI, string) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	c := &bootstrapAPI{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	dir := t.TempDir() + "/trust"
	b, err := OpenBootstrap(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	return b, c, dir
}
func TestBootstrapRestartNeverRepairsDeletedTrust(t *testing.T) {
	b, c, dir := bootstrapFixture(t)
	require.NoError(t, b.Provision(context.Background(), c, "fixture", "https://relay:5053"))
	require.NoError(t, b.Check(context.Background(), c))
	var secret corev1.Secret
	require.NoError(t, c.Get(context.Background(), b.TransportKey(), &secret))
	require.NoError(t, c.Delete(context.Background(), &secret))
	require.Error(t, b.Check(context.Background(), c))
	require.NoError(t, b.Close())
	restarted, err := OpenBootstrap(dir)
	require.NoError(t, err)
	defer restarted.Close()
	require.Error(t, restarted.Provision(context.Background(), c, "fixture", "https://relay:5053"))
	require.Error(t, restarted.Check(context.Background(), c))
	require.Equal(t, 3, c.creates, "restart must not recreate trust")
}
func TestBootstrapInterruptedProvisioningRemainsClosed(t *testing.T) {
	b, c, _ := bootstrapFixture(t)
	c.failCreate = 2
	require.Error(t, b.Provision(context.Background(), c, "fixture", "https://relay:5053"))
	require.Error(t, b.Check(context.Background(), c))
	require.Error(t, b.Provision(context.Background(), c, "fixture", "https://relay:5053"))
	require.Equal(t, 2, c.creates)
}
func TestBootstrapFreshReadsFenceChangesAndReset(t *testing.T) {
	for _, change := range []string{"unavailable", "transport", "signing", "disabled", "authority-generation"} {
		t.Run(change, func(t *testing.T) {
			b, c, _ := bootstrapFixture(t)
			ctx := context.Background()
			require.NoError(t, b.Provision(ctx, c, "fixture", "https://relay:5053"))
			switch change {
			case "unavailable":
				c.failRead = true
			case "transport", "signing":
				key := b.TransportKey()
				if change == "signing" {
					key = b.SigningKey()
				}
				var s corev1.Secret
				require.NoError(t, c.Get(ctx, key, &s))
				s.Annotations = map[string]string{"rotation": "observed"}
				require.NoError(t, c.Update(ctx, &s))
			default:
				var a api.SandboxExecutionAuthority
				require.NoError(t, c.Get(ctx, b.AuthorityKey(), &a))
				if change == "disabled" {
					a.Spec.Enabled = false
				}
				a.Generation++
				require.NoError(t, c.Update(ctx, &a))
			}
			require.Error(t, b.Check(ctx, c))
			require.Error(t, b.Rotate(ctx, c))
		})
	}
}
func TestBootstrapRotationRetainsInstallationAndRequiresCleanup(t *testing.T) {
	b, c, _ := bootstrapFixture(t)
	ctx := context.Background()
	require.NoError(t, b.Provision(ctx, c, "fixture", "https://relay:5053"))
	old := append([]byte(nil), b.Identity().ClientCertificate...)
	id := b.InstallationID()
	require.Error(t, b.Rotate(ctx, c), "must latch stop before rotating")
	require.NoError(t, b.Disable())
	require.NoError(t, b.Rotate(ctx, c)) // caller must separately prove broker cleanup
	require.Equal(t, id, b.InstallationID())
	require.NotEqual(t, old, b.Identity().ClientCertificate)
	require.NoError(t, b.Check(ctx, c))
	require.Equal(t, 3, c.creates)
	var a api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, b.AuthorityKey(), &a))
	require.True(t, a.Spec.Enabled)
}

func TestBootstrapRotationRetargetsVerifiedPrivateRelay(t *testing.T) {
	b, c, dir := bootstrapFixture(t)
	ctx := context.Background()
	require.NoError(t, b.Provision(ctx, c, "fixture", "https://192.168.64.67:5053"))
	require.NoError(t, b.Disable())
	for _, endpoint := range []string{"http://192.168.64.68:5053", "https://8.8.8.8:5053", "https://192.168.64.68:5054", "https://relay.example:5053"} {
		require.Error(t, b.RotateEndpoint(ctx, c, endpoint))
		require.True(t, b.Disabled())
	}
	require.NoError(t, b.RotateEndpoint(ctx, c, "https://192.168.64.68:5053"))
	require.NoError(t, b.Check(ctx, c))
	var transport corev1.Secret
	require.NoError(t, c.Get(ctx, b.TransportKey(), &transport))
	require.Equal(t, "https://192.168.64.68:5053", string(transport.Data["endpoint"]))
	require.NoError(t, b.Close())
	reopened, err := OpenBootstrap(dir)
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.Check(ctx, c))
}

func TestLocalStopRevokesDespiteFailedTrustWrite(t *testing.T) {
	trust, _, _ := bootstrapFixture(t)
	broker, p, _, r, key, _ := setup(t)
	h := authorize(t, broker, r, key, 1)
	_, err := broker.Ensure(context.Background(), r)
	require.NoError(t, err)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: broker, Authority: auth, Profile: Profile{Image: "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3", ManifestSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(trust.journal.dir)) // injected durable latch failure
	require.Error(t, trust.Stop(context.Background(), bridge))
	require.False(t, p.w.alive())
	state, err := broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.True(t, state.Revoked)
}

func TestBootstrapIssuerInitializationDoesNotRevokeAndCatalogCannotChange(t *testing.T) {
	b, c, _ := bootstrapFixture(t)
	ctx := context.Background()
	require.NoError(t, b.Provision(ctx, c, "fixture", "https://relay:5053"))
	var a api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, b.AuthorityKey(), &a))
	a.Status.AuthorityGeneration = 1
	a.Status.Enabled = true
	require.NoError(t, c.Update(ctx, &a))
	require.NoError(t, b.Check(ctx, c))
	require.NoError(t, b.BindCatalog("approved-profile"))
	require.NoError(t, b.BindCatalog("approved-profile"))
	require.Error(t, b.BindCatalog("changed-profile"))
}

func (c *bootstrapAPI) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if c.failUpdate {
		return errors.New("injected resource version conflict")
	}
	return c.Client.Update(ctx, o, opts...)
}
func TestBootstrapRotationConflictRemainsClosedAcrossRestart(t *testing.T) {
	b, c, dir := bootstrapFixture(t)
	ctx := context.Background()
	require.NoError(t, b.Provision(ctx, c, "fixture", "https://relay:5053"))
	require.NoError(t, b.Disable())
	c.failUpdate = true
	require.Error(t, b.Rotate(ctx, c))
	require.True(t, b.Disabled())
	require.NoError(t, b.Close())
	restarted, err := OpenBootstrap(dir)
	require.NoError(t, err)
	defer restarted.Close()
	require.True(t, restarted.Disabled())
	require.Error(t, restarted.Rotate(ctx, c))
	require.Equal(t, 3, c.creates)
}
