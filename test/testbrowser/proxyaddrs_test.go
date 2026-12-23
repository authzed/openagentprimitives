//go:build integration || e2e

package testbrowser

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The containerized Chrome dials host.docker.internal:<port> for its proxy, and
// the gate must be listening wherever that name lands. These cases pin which
// host addresses that is on each kind of engine.
func TestProxyListenAddrs(t *testing.T) {
	const loopback = "127.0.0.1:41234"
	hostIPs := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("10.1.0.7"), net.ParseIP("172.17.0.1")}

	cases := []struct {
		name       string
		gatewayIPs []string
		want       []string
	}{
		{
			name:       "native engine, gateway is a host address: loopback plus the gateway on the same port",
			gatewayIPs: []string{"172.17.0.1"},
			want:       []string{loopback, "172.17.0.1:41234"},
		},
		{
			name:       "desktop engine, gateway lives in the engine VM: loopback only",
			gatewayIPs: []string{"192.168.65.1"},
			want:       []string{loopback},
		},
		{
			name:       "no gateway reported: loopback only",
			gatewayIPs: nil,
			want:       []string{loopback},
		},
		{
			name:       "gateway is loopback itself: loopback only, never bound twice",
			gatewayIPs: []string{"127.0.0.1"},
			want:       []string{loopback},
		},
		{
			name:       "unparseable gateway: loopback only",
			gatewayIPs: []string{"not-an-ip"},
			want:       []string{loopback},
		},
		{
			name:       "several networks, one gateway reported twice: each host address bound once",
			gatewayIPs: []string{"172.17.0.1", "192.168.65.1", "10.1.0.7", "172.17.0.1"},
			want:       []string{loopback, "172.17.0.1:41234", "10.1.0.7:41234"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := proxyListenAddrs(loopback, tc.gatewayIPs, hostIPs)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestProxyListenAddrs_MalformedLoopbackAddrErrors(t *testing.T) {
	_, err := proxyListenAddrs("no-port", []string{"172.17.0.1"}, []net.IP{net.ParseIP("172.17.0.1")})
	require.Error(t, err)
}
