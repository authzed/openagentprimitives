//go:build darwin && arm64

package desktopcmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/linkinstall"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/instance"
)

func TestInstalledAgentClass(t *testing.T) {
	key := client.ObjectKey{Namespace: demoChatNamespace, Name: "demo-agent"}
	withSource := func(src instance.OapSource) *spiceboxv1alpha1.AgentClass {
		raw, err := instance.MarshalOapSource(src)
		require.NoError(t, err)
		return &spiceboxv1alpha1.AgentClass{ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace, Name: key.Name,
			Annotations: map[string]string{instance.AnnotationOapSource: raw},
		}}
	}
	statusOnly := &spiceboxv1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Status: spiceboxv1alpha1.AgentClassStatus{OapInstall: &spiceboxv1alpha1.OapInstallStatus{
			Version: "1.3.0", Digest: "sha256:aa", SourceKind: "registry", SourceRef: "ghcr.io/acme/agents/demo-agent:1.3.0",
		}},
	}
	bare := &spiceboxv1alpha1.AgentClass{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	malformed := &spiceboxv1alpha1.AgentClass{ObjectMeta: metav1.ObjectMeta{
		Namespace: key.Namespace, Name: key.Name,
		Annotations: map[string]string{instance.AnnotationOapSource: "{not json"},
	}}

	cases := []struct {
		name    string
		live    *spiceboxv1alpha1.AgentClass
		want    linkinstall.Installed
		wantErr bool
	}{
		{name: "absent: not installed, no error", want: linkinstall.Installed{}},
		{name: "annotated from a registry: version and source from oap-source",
			live: withSource(instance.OapSource{Version: "1.4.0", SourceKind: "registry", Ref: "ghcr.io/acme/agents/demo-agent:1.4.0"}),
			want: linkinstall.Installed{Found: true, Version: "1.4.0", Source: "ghcr.io/acme/agents/demo-agent:1.4.0"}},
		{name: "annotated from a file: version, but no source recorded",
			live: withSource(instance.OapSource{Version: "1.4.0", SourceKind: "file"}),
			want: linkinstall.Installed{Found: true, Version: "1.4.0"}},
		{name: "annotation stripped: version and source from status mirror", live: statusOnly,
			want: linkinstall.Installed{Found: true, Version: "1.3.0", Source: "ghcr.io/acme/agents/demo-agent:1.3.0"}},
		{name: "not from a bundle: found, version unknown", live: bare, want: linkinstall.Installed{Found: true}},
		{name: "malformed annotation: error, so the link is refused", live: malformed, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(desktopGraphScheme(t)).WithStatusSubresource(&spiceboxv1alpha1.AgentClass{})
			if tc.live != nil {
				b = b.WithObjects(tc.live)
			}
			got, err := installedAgentClass(t.Context(), b.Build(), key)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestInstalledLinkAgent_Failures(t *testing.T) {
	withClass := &oap.Bundle{Manifests: []byte("apiVersion: agentprimitives.authzed.com/v1alpha1\nkind: AgentClass\nmetadata: {name: demo-agent}\nspec: {}\n")}
	noClass := &oap.Bundle{Manifests: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings}\n")}
	connectBoom := errors.New("dial tcp: refused")
	cases := []struct {
		name       string
		bundle     *oap.Bundle
		running    bool
		connectErr error
		wantIs     error
		wantText   string
	}{
		{name: "no AgentClass in the bundle: an unreadable bundle, not a lookup failure", bundle: noClass, running: true, wantIs: linkinstall.ErrUnreadableBundle},
		{name: "cluster not running: errClusterNotRunning", bundle: withClass, wantIs: errClusterNotRunning},
		{name: "client cannot connect: through the clusterBundle seam, wrapped", bundle: withClass, running: true, connectErr: connectBoom,
			wantIs: connectBoom, wantText: "connect to the local cluster"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := clusterBundle
			t.Cleanup(func() { clusterBundle = orig })
			clusterBundle = func(*apcmd.Globals) (*kube.Bundle, error) { return nil, tc.connectErr }
			s := stateForTest(t)
			s.running = tc.running
			s.dg = &apcmd.Globals{Kubeconfig: "unused"}
			_, err := s.installedLinkAgent(t.Context(), tc.bundle)
			require.ErrorIs(t, err, tc.wantIs)
			if tc.wantText != "" {
				assert.Contains(t, err.Error(), tc.wantText)
			}
		})
	}
}
