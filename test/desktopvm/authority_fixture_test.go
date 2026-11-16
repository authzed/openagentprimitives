//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestInvocationAuthorityRequiresMatchingRuntimeSecret(t *testing.T) {
	a := api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Name: "authority", Namespace: "system"}, Spec: api.SandboxExecutionAuthoritySpec{Enabled: true, InstallationID: "installation", TransportSecretName: "transport"}}
	d := appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "operator", Env: []corev1.EnvVar{{Name: "AP_EXECUTION_AUTHORITY", Value: "system/authority"}, {Name: "AP_DESKTOP_EXECUTION_BRIDGE_SECRET", Value: "system/transport"}}}}}}}}
	require.NoError(t, validateAuthorityWiring(a, d))
	d.Spec.Template.Spec.Containers[0].Env[1].Value = "system/different"
	require.Error(t, validateAuthorityWiring(a, d))
}
