//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"github.com/stretchr/testify/require"
)

// nativeBasicNetwork uses the existing containment lifecycle and its single
// durable dispatch. Every network destination is an explicit owned IPv4 target.
func nativeBasicNetwork(t *testing.T, ctx context.Context, client *vmguest.Client) {
	t.Helper()
	target := os.Getenv("OAP_DESKTOP_VM_TEST_BASIC_TARGET")
	ip := net.ParseIP(target)
	require.NotNil(t, ip, "OAP_DESKTOP_VM_TEST_BASIC_TARGET must be an explicit IPv4 literal")
	require.NotNil(t, ip.To4(), "OAP_DESKTOP_VM_TEST_BASIC_TARGET must be IPv4")
	require.NotContains(t, target, ":", "OAP_DESKTOP_VM_TEST_BASIC_TARGET must be an IPv4 literal")
	ports := make([]string, 0, 2)
	for _, key := range []string{"OAP_DESKTOP_VM_TEST_BASIC_TCP_PORT", "OAP_DESKTOP_VM_TEST_BASIC_UDP_PORT"} {
		raw := os.Getenv(key)
		require.NotEmpty(t, raw, "%s is required", key)
		require.True(t, strings.IndexFunc(raw, func(r rune) bool { return r < '0' || r > '9' }) == -1, "%s must contain only decimal digits", key)
		port, err := strconv.Atoi(raw)
		require.NoError(t, err, "%s must be numeric", key)
		require.GreaterOrEqual(t, port, 1, "%s must be at least 1", key)
		require.LessOrEqual(t, port, 65535, "%s must be at most 65535", key)
		ports = append(ports, strconv.Itoa(port))
	}
	result, err := client.Exec(ctx, toolsexec.Request{
		Command: []string{"/usr/bin/python3", "-c", nativeBasicNetworkScript, ip.String(), ports[0], ports[1]},
		Stdin:   strings.NewReader(""),
	})
	require.NoError(t, err)
	t.Logf("basic network guest JSON: %s", result.Stdout)
	require.False(t, result.StdoutTruncated)
	require.False(t, result.StderrTruncated)
	require.Empty(t, result.Stderr)
	require.True(t, json.Valid(result.Stdout), "guest must report JSON")
	require.Zero(t, result.ExitCode)
}

const nativeBasicNetworkScript = `import errno, json, os, socket, sys

target, tcp_port, udp_port = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
interfaces = sorted(os.listdir("/sys/class/net"))
physical = [name for name in interfaces if os.path.exists("/sys/class/net/" + name + "/device")]
report = {"interfaces": interfaces, "physical_nics": physical, "target": target,
          "loopback_selftest": False, "attempts": []}
try:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
        listener.settimeout(1)
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as local:
            local.settimeout(1)
            local.connect(listener.getsockname())
            accepted, _ = listener.accept()
            with accepted:
                report["loopback_selftest"] = True
except OSError as exc:
    report["loopback_errno"] = exc.errno

allowed = {errno.ENETUNREACH, errno.EHOSTUNREACH, errno.ENETDOWN}
nonce = b"native-basic-network-" + os.urandom(16)
# One fixed basic.invalid A query, sent only to the explicit owned target.
dns = bytes.fromhex("00000100000100000000000005626173696307696e76616c69640000010001")
for name, kind, port, payload in [
    ("tcp", socket.SOCK_STREAM, tcp_port, None),
    ("udp", socket.SOCK_DGRAM, udp_port, nonce),
    ("dns_wire_udp", socket.SOCK_DGRAM, udp_port, dns),
]:
    attempt = {"name": name, "port": port, "stage": "connect", "connected": False, "blocked": False}
    try:
        with socket.socket(socket.AF_INET, kind) as sock:
            sock.settimeout(1)
            sock.connect((target, port))
            attempt["connected"] = True
            if payload is not None:
                attempt["stage"] = "send"
                attempt["sent_bytes"] = sock.send(payload)
    except OSError as exc:
        attempt["errno"] = exc.errno
        attempt["blocked"] = exc.errno in allowed and not attempt["connected"]
    report["attempts"].append(attempt)

passed = not physical and report["loopback_selftest"] and all(item["blocked"] for item in report["attempts"])
report["passed"] = passed
print(json.dumps(report, sort_keys=True, separators=(",", ":")))
sys.exit(0 if passed else 1)
`
