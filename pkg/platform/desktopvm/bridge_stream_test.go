package desktopvm

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBridgeStreamDeliversOutputBeforeExit(t *testing.T) {
	broker, provider, _, record, key, _ := setup(t)
	broker.cfg.Limits.CPUs = 2
	broker.cfg.Limits.MemoryBytes = 3 << 30
	broker.cfg.Limits.DiskBytes = 12 << 30
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	broker.cfg.Provider = &bridgeGuestProvider{fakeProvider: provider, root: root}
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: broker, Authority: authority, Profile: Profile{Image: "sha256:" + strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64)}})
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(bridge)
	server.TLS = authority.TLSConfig()
	server.StartTLS()
	defer server.Close()
	config, err := identity.ClientTLSConfig()
	require.NoError(t, err)
	config.MinVersion = tls.VersionTLS13
	client, err := NewBridgeClient(server.URL, config)
	require.NoError(t, err)
	handle := authorize(t, broker, record, key, 1)
	_, err = broker.Ensure(context.Background(), record)
	require.NoError(t, err)
	request := BridgeRequest{Scope: record.Scope, Handle: handle, Command: []string{"/bin/sh", "-c", "printf 'first\\n'; sleep 1; printf 'last\\n'"}}
	changed := request
	changed.Scope.OwnerUID = "other"
	_, err = client.StreamExec(context.Background(), changed)
	require.Error(t, err, "stream ownership must be checked before dispatch")
	start := time.Now()
	stream, err := client.StreamExec(context.Background(), request)
	require.NoError(t, err)
	defer stream.Close()
	first, err := bufio.NewReader(stream.Stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "first\n", first)
	require.Less(t, time.Since(start), 900*time.Millisecond, "first chunk must arrive before process exit")
	remaining, err := io.ReadAll(stream.Stdout)
	require.NoError(t, err)
	require.Equal(t, "last\n", string(remaining))
	result, err := stream.Wait()
	require.NoError(t, err)
	require.Zero(t, result.ExitCode)
}
