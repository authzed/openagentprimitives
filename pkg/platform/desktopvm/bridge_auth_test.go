package desktopvm

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBridgeAuthority(t *testing.T) {
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	other, err := NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := NewBridgeAuthority("installation", identity)
	require.NoError(t, err)
	for _, tt := range []struct {
		name        string
		credentials BridgeIdentity
		allowed     bool
	}{
		{"pinned installation", identity, true}, {"other installation", other, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host, peer := net.Pipe()
			require.NoError(t, authority.Track(host))
			defer host.Close()
			defer peer.Close()
			server := tls.Server(host, authority.TLSConfig())
			clientConfig, err := identity.ClientTLSConfig()
			require.NoError(t, err)
			// Keep the server trust root, replace only client identity.
			cert, err := tls.X509KeyPair(tt.credentials.ClientCertificate, tt.credentials.ClientKey)
			require.NoError(t, err)
			clientConfig.Certificates = []tls.Certificate{cert}
			client := tls.Client(peer, clientConfig)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			serverResult := make(chan error, 1)
			go func() { serverResult <- server.HandshakeContext(ctx) }()
			clientErr := client.HandshakeContext(ctx)
			serverErr := <-serverResult
			if tt.allowed {
				require.NoError(t, clientErr)
				require.NoError(t, serverErr)
			} else {
				require.Error(t, serverErr)
			}
		})
	}
	host, peer := net.Pipe()
	defer peer.Close()
	require.NoError(t, authority.Track(host))
	stopped := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, peer); stopped <- err }()
	require.NoError(t, authority.Revoke())
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("credential revocation left existing stream open")
	}
	next, remote := net.Pipe()
	defer next.Close()
	defer remote.Close()
	require.Error(t, authority.Track(next))
}

func TestGuestCannotReachControlProtocol(t *testing.T) {
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := NewBridgeAuthority("installation", identity)
	require.NoError(t, err)
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	server := tls.Server(host, authority.TLSConfig())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- server.HandshakeContext(ctx) }()
	// Task 5 health frame, then a forged provision verb. Neither is TLS.
	go func() { _, _ = guest.Write([]byte{1, 13, 0, 0, 0, 9, 'p', 'r', 'o', 'v', 'i', 's', 'i', 'o', 'n'}) }()
	require.Error(t, <-result)
}
