package desktopvm

import (
	"context"
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Config is supplied by trusted operator startup, never sandbox.config. The
// latter can select only the approved profile/manifest, not transport credentials.
type Config struct {
	InstallationID string
	Client         *host.BridgeClient
	FileBytes      int64
}

func NewRuntime(c Config) (*Runtime, error) {
	if c.InstallationID == "" || c.Client == nil || c.FileBytes <= 0 {
		return nil, fmt.Errorf("invalid Desktop bridge configuration")
	}
	return &Runtime{config: c}, nil
}

// RuntimeFromSecret resolves only trusted startup configuration. The authority's
// actual transport reference must match; an arbitrary TLS Secret is insufficient.
func RuntimeFromSecret(ctx context.Context, reader client.Reader, authority, transport client.ObjectKey) (*Runtime, error) {
	if reader == nil || authority.Namespace == "" || authority.Name == "" || transport.Namespace != authority.Namespace || transport.Name == "" {
		return nil, fmt.Errorf("invalid Desktop execution Secret reference")
	}
	var a api.SandboxExecutionAuthority
	if err := reader.Get(ctx, authority, &a); err != nil {
		return nil, err
	}
	if !a.Spec.Enabled || !a.DeletionTimestamp.IsZero() || a.Spec.TransportSecretName != transport.Name {
		return nil, fmt.Errorf("Desktop execution transport does not match enabled authority")
	}
	var s corev1.Secret
	if err := reader.Get(ctx, transport, &s); err != nil {
		return nil, err
	}
	if !s.DeletionTimestamp.IsZero() || string(s.Data["installation-id"]) != a.Spec.InstallationID {
		return nil, fmt.Errorf("Desktop execution installation mismatch")
	}
	identity := host.BridgeIdentity{CA: s.Data["ca.crt"], ClientCertificate: s.Data["tls.crt"], ClientKey: s.Data["tls.key"]}
	tlsConfig, err := identity.ClientTLSConfig()
	if err != nil {
		return nil, err
	}
	bridge, err := host.NewBridgeClient(string(s.Data["endpoint"]), tlsConfig)
	if err != nil {
		return nil, err
	}
	return NewRuntime(Config{InstallationID: a.Spec.InstallationID, Client: bridge, FileBytes: 64 << 20})
}
