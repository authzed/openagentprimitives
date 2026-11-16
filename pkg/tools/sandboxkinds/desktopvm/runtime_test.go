package desktopvm

import (
	"context"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestRuntimeRejectsSessionAndForeignHandles(t *testing.T) {
	r := &Runtime{}
	_, err := r.Ensure(context.Background(), sandboxkinds.EnsureRequest{})
	require.ErrorContains(t, err, "session")
	for _, h := range []sandboxkinds.Handle{{Kind: "pod", Ref: "ns/pod"}, {Kind: Name, Ref: "bad"}, {Kind: Name, Prewarmed: true, Ref: "bad"}} {
		_, err = r.Executor(h)
		require.Error(t, err)
		require.Zero(t, r.MaxBufferedFileBytes(h))
		require.Error(t, r.Teardown(context.Background(), h))
	}
}

func TestTrustedSecretMustMatchAuthority(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	identity, err := host.NewBridgeIdentity()
	require.NoError(t, err)
	a := &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Name: "authority", Namespace: "fixture"}, Spec: api.SandboxExecutionAuthoritySpec{Enabled: true, InstallationID: "install", TransportSecretName: "transport"}}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "transport", Namespace: "fixture"}, Data: map[string][]byte{"ca.crt": identity.CA, "tls.crt": identity.ClientCertificate, "tls.key": identity.ClientKey, "installation-id": []byte("install"), "endpoint": []byte("https://relay:5053")}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, s).Build()
	_, err = RuntimeFromSecret(context.Background(), c, client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(s))
	require.NoError(t, err)
	a.Spec.TransportSecretName = "other"
	require.NoError(t, c.Update(context.Background(), a))
	_, err = RuntimeFromSecret(context.Background(), c, client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(s))
	require.Error(t, err)
}
