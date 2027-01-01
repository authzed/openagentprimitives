package main

import (
	"context"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

func TestExecutionAuthorityAbsentConfigurationDoesNotRequireBackend(t *testing.T) {
	t.Setenv("AP_EXECUTION_AUTHORITY", "")
	t.Setenv("AP_EXECUTION_SIGNING_SECRET", "")
	key, signer, err := executionAuthorityConfig(context.Background(), nil)
	require.NoError(t, err)
	require.Empty(t, key.Name)
	require.Nil(t, signer)
}
func TestExecutionAuthorityPartialConfigurationDenies(t *testing.T) {
	t.Setenv("AP_EXECUTION_AUTHORITY", "ns/install")
	t.Setenv("AP_EXECUTION_SIGNING_SECRET", "")
	_, _, err := executionAuthorityConfig(context.Background(), nil)
	require.Error(t, err)
}

func TestExecutionSigningSecretRotationDeniesExistingIssuer(t *testing.T) {
	t.Setenv("AP_EXECUTION_AUTHORITY", "default/install")
	t.Setenv("AP_EXECUTION_SIGNING_SECRET", "signing")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "signing", UID: "signing-uid"}, Data: map[string][]byte{"execution-signing-key": []byte(strings.Repeat("01", 32))}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Name: "install", Namespace: "default"}, Spec: api.SandboxExecutionAuthoritySpec{SigningSecretName: "signing"}}).Build()
	_, signer, err := executionAuthorityConfig(context.Background(), c)
	require.NoError(t, err)
	_, err = signer.Sign([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(secret), secret))
	secret.Data["execution-signing-key"] = []byte(strings.Repeat("02", 32))
	require.NoError(t, c.Update(context.Background(), secret))
	_, err = signer.Sign([]byte("payload"))
	require.Error(t, err)
}

func TestExecutionSignerCannotIgnoreChangedInstallationSigningReference(t *testing.T) {
	t.Setenv("AP_EXECUTION_AUTHORITY", "default/install")
	t.Setenv("AP_EXECUTION_SIGNING_SECRET", "signing")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "signing", UID: "signing-uid"}, Data: map[string][]byte{"execution-signing-key": []byte(strings.Repeat("01", 32))}}
	install := &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "install", UID: "install-uid"}, Spec: api.SandboxExecutionAuthoritySpec{SigningSecretName: "signing"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, install).Build()
	_, signer, err := executionAuthorityConfig(context.Background(), c)
	require.NoError(t, err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(install), install))
	install.Spec.SigningSecretName = "new-signing"
	require.NoError(t, c.Update(context.Background(), install))
	_, err = signer.Sign([]byte("payload"))
	require.Error(t, err)
}
