//go:build integration

package desktopvm

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The write races below go to an actual API server, preserving UID/RV CAS.
func TestBootstrapEnvtestAuthorityInitializationAndCredentialEpochs(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	b, err := OpenBootstrap(filepath.Join(t.TempDir(), "trust"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	require.NoError(t, b.Provision(ctx, env.Client, "default", "https://fixture.invalid:5053"))
	var install api.SandboxExecutionAuthority
	require.NoError(t, env.Client.Get(ctx, b.AuthorityKey(), &install))
	require.Zero(t, install.Status.AuthorityGeneration)
	require.NotEmpty(t, install.UID)
	require.NotEmpty(t, install.ResourceVersion)
	authority := &executionlease.KubernetesAuthority{Client: env.Client, Reader: env.Client, Installation: b.AuthorityKey()}
	_, err = authority.ObserveInstallation(ctx)
	require.NoError(t, err)
	require.NoError(t, env.Client.Get(ctx, b.AuthorityKey(), &install))
	require.EqualValues(t, 1, install.Status.AuthorityGeneration)
	require.NoError(t, b.Check(ctx, env.Client), "first issuer status initialization must not revoke the host")
	var signing corev1.Secret
	require.NoError(t, env.Client.Get(ctx, b.SigningKey(), &signing))
	before := signing.DeepCopy()
	signing.Data["execution-signing-key"] = []byte("rotated")
	require.NoError(t, env.Client.Update(ctx, &signing))
	require.Equal(t, before.UID, signing.UID)
	require.NotEqual(t, before.ResourceVersion, signing.ResourceVersion)
	require.Error(t, b.Check(ctx, env.Client))
	require.True(t, b.Disabled())
}

type conflictTransportUpdate struct {
	client.Client
	key   client.ObjectKey
	raced bool
}

func (c *conflictTransportUpdate) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if client.ObjectKeyFromObject(o) == c.key && !c.raced {
		c.raced = true
		var other corev1.Secret
		if err := c.Client.Get(ctx, c.key, &other); err != nil {
			return err
		}
		other.Annotations = map[string]string{"fixture": "concurrent-update"}
		if err := c.Client.Update(ctx, &other); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, o, opts...)
}
func TestBootstrapEnvtestRotationConflictClosesAdmission(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "trust")
	b, err := OpenBootstrap(dir)
	require.NoError(t, err)
	require.NoError(t, b.Provision(ctx, env.Client, "default", "https://fixture.invalid:5053"))
	require.NoError(t, b.Disable())
	c := &conflictTransportUpdate{Client: env.Client, key: b.TransportKey()}
	err = b.Rotate(ctx, c)
	require.True(t, apierrors.IsConflict(err), "must retain the real API conflict: %v", err)
	require.True(t, c.raced)
	require.True(t, b.Disabled())
	key := b.TransportKey()
	require.NoError(t, b.Close())
	reopened, err := OpenBootstrap(dir)
	require.NoError(t, err)
	defer reopened.Close()
	require.True(t, reopened.Disabled())
	require.Error(t, reopened.Check(ctx, env.Client))
	var secret corev1.Secret
	require.NoError(t, env.Client.Get(ctx, key, &secret))
	require.Equal(t, "concurrent-update", secret.Annotations["fixture"])
}

type conflictProvisionCreate struct {
	client.Client
	raced bool
}

func (c *conflictProvisionCreate) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	if secret, ok := o.(*corev1.Secret); ok && !c.raced {
		c.raced = true
		competing := secret.DeepCopy()
		competing.Data = map[string][]byte{"fixture": []byte("concurrent-provisioner")}
		if err := c.Client.Create(ctx, competing); err != nil {
			return err
		}
	}
	return c.Client.Create(ctx, o, opts...)
}
func TestBootstrapEnvtestProvisioningConflictPersistsClosed(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "trust")
	b, err := OpenBootstrap(dir)
	require.NoError(t, err)
	competing := &conflictProvisionCreate{Client: env.Client}
	err = b.Provision(ctx, competing, "default", "https://fixture.invalid:5053")
	require.True(t, apierrors.IsAlreadyExists(err), "real API create conflict: %v", err)
	require.True(t, competing.raced)
	require.True(t, b.Disabled())
	require.NoError(t, b.Close())
	reopened, err := OpenBootstrap(dir)
	require.NoError(t, err)
	defer reopened.Close()
	require.True(t, reopened.Disabled())
	require.Error(t, reopened.Provision(ctx, env.Client, "default", "https://fixture.invalid:5053"))
}

func TestBootstrapEnvtestPinsActualAuthorityAndBothSecrets(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	for _, mutation := range []string{"authority-enable", "authority-ref", "authority-uid", "transport-data", "transport-uid", "transport-rotate-back", "signing-data", "signing-uid"} {
		t.Run(mutation, func(t *testing.T) {
			b, err := OpenBootstrap(filepath.Join(t.TempDir(), "trust"))
			require.NoError(t, err)
			defer b.Close()
			require.NoError(t, b.Provision(ctx, env.Client, "default", "https://fixture.invalid:5053"))
			if strings.HasPrefix(mutation, "authority") {
				var a api.SandboxExecutionAuthority
				require.NoError(t, env.Client.Get(ctx, b.AuthorityKey(), &a))
				switch mutation {
				case "authority-enable":
					a.Spec.Enabled = false
					require.NoError(t, env.Client.Update(ctx, &a))
				case "authority-ref":
					a.Spec.TransportSecretName = "foreign"
					require.NoError(t, env.Client.Update(ctx, &a))
				case "authority-uid":
					old := a.UID
					require.NoError(t, env.Client.Delete(ctx, &a))
					a.UID = ""
					a.ResourceVersion = ""
					require.NoError(t, env.Client.Create(ctx, &a))
					require.NotEqual(t, old, a.UID)
				}
			} else {
				key := b.TransportKey()
				if strings.HasPrefix(mutation, "signing") {
					key = b.SigningKey()
				}
				var s corev1.Secret
				require.NoError(t, env.Client.Get(ctx, key, &s))
				old := s.DeepCopy()
				if strings.HasSuffix(mutation, "uid") {
					require.NoError(t, env.Client.Delete(ctx, &s))
					s.UID = ""
					s.ResourceVersion = ""
					require.NoError(t, env.Client.Create(ctx, &s))
					require.NotEqual(t, old.UID, s.UID)
				} else {
					s.Data = map[string][]byte{"fixture": []byte("changed")}
					require.NoError(t, env.Client.Update(ctx, &s))
					if mutation == "transport-rotate-back" {
						s.Data = old.Data
						require.NoError(t, env.Client.Update(ctx, &s))
						require.NotEqual(t, old.ResourceVersion, s.ResourceVersion)
					}
				}
			}
			require.Error(t, b.Check(ctx, env.Client))
			require.True(t, b.Disabled())
		})
	}
}
