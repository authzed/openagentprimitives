//go:build darwin && arm64

package vz

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// Accept one TCP/authentication only; further authentication cannot rescue a
// late relay operation. Multiple session channels use that one transport.
func relaySSHFixture(t *testing.T, mode string) (string, *ssh.ClientConfig, <-chan string, *atomic.Int32) {
	t.Helper()
	signer, _ := generateTestSSHKeypair(t)
	cfg := newTestServerConfig(t, signer.PublicKey())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	commands := make(chan string, 16)
	count := &atomic.Int32{}
	var mu sync.Mutex
	var raw net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		mu.Lock()
		raw = conn
		mu.Unlock()
		defer conn.Close()
		_ = listener.Close()
		server, channels, requests, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		count.Add(1)
		defer server.Close()
		go ssh.DiscardRequests(requests)
		sessions := 0
		for incoming := range channels {
			sessions++
			if mode == "hang-open" && sessions > 1 {
				commands <- "blocked-session-open"
				continue
			}
			ch, requests, err := incoming.Accept()
			if err != nil {
				return
			}
			request, ok := <-requests
			if !ok {
				ch.Close()
				continue
			}
			var command struct{ Command string }
			if err := ssh.Unmarshal(request.Payload, &command); err != nil {
				ch.Close()
				return
			}
			commands <- command.Command
			_ = request.Reply(true, nil)
			if command.Command == "cat /etc/rancher/k3s/k3s.yaml" {
				if mode == "hang-fetch" {
					_ = server.Wait()
					return
				}
				if mode == "empty-fetch-first" && sessions == 1 {
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					_ = ch.Close()
					continue
				}
				_, _ = ch.Write([]byte("apiVersion: v1\n"))
			} else {
				if mode == "disconnect" {
					server.Close()
					return
				}
				if mode == "hang-command" {
					_ = server.Wait()
					return
				}
				if mode != "empty" {
					_, _ = ch.Write([]byte(map[bool]string{true: "started", false: "stopped"}[command.Command != "systemctl stop apvmrelay.service && printf stopped"]))
				}
			}
			status := uint32(0)
			if mode == "exit" && sessions > 1 {
				status = 1
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			_ = ch.Close()
			// Separate from authentication count: next channel can deliberately stall.

		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		if raw != nil {
			_ = raw.Close()
		}
		mu.Unlock()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("SSH fixture did not stop")
		}
	})
	return listener.Addr().String(), &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey()}, commands, count
}

func TestRetainedRelaySSHOneAuthenticationAndClearedFetchDeadline(t *testing.T) {
	address, cfg, commands, auth := relaySSHFixture(t, "")
	provider := New(desktop.VMConfig{RetainExecutionSSH: true})
	raw, err := provider.kubeconfigSSH(context.Background(), address, cfg, time.Second, time.Millisecond, 250*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "apiVersion: v1\n", string(raw))
	require.Equal(t, "cat /etc/rancher/k3s/k3s.yaml", <-commands)
	time.Sleep(300 * time.Millisecond) // beyond the original raw-socket deadline
	startCtx, startCancel := context.WithCancel(context.Background())
	require.NoError(t, provider.ExecutionRelay(startCtx, true))
	startCancel() // a completed command's callback must not poison later STOP

	require.Equal(t, "test -x /usr/local/bin/apvmrelay && systemctl start apvmrelay.service && systemctl is-active --quiet apvmrelay.service && printf started", <-commands)
	require.NoError(t, provider.ExecutionRelay(context.Background(), false))
	require.Equal(t, "systemctl stop apvmrelay.service && printf stopped", <-commands)
	require.EqualValues(t, 1, auth.Load())
	require.NoError(t, provider.Stop(context.Background())) // no native VM in this fixture
	require.Error(t, provider.ExecutionRelay(context.Background(), true))
}

func TestRetainedRelaySSHOptOutDoesNotRetain(t *testing.T) {
	address, cfg, _, _ := relaySSHFixture(t, "")
	provider := New(desktop.VMConfig{})
	_, err := provider.kubeconfigSSH(context.Background(), address, cfg, time.Second, time.Millisecond, time.Second)
	require.NoError(t, err)
	require.ErrorContains(t, provider.ExecutionRelay(context.Background(), true), "not enabled")
}

func TestRetainedRelaySSHCancellationAndBrokenTransportFailClosed(t *testing.T) {
	for _, mode := range []string{"hang-open", "hang-command", "disconnect", "empty", "exit"} {
		t.Run(mode, func(t *testing.T) {
			address, cfg, commands, _ := relaySSHFixture(t, mode)
			provider := New(desktop.VMConfig{RetainExecutionSSH: true})
			var dials atomic.Int32
			provider.relayDial = func(ctx context.Context, addr string) (net.Conn, error) {
				dials.Add(1)
				return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			}
			_, err := provider.kubeconfigSSH(context.Background(), address, cfg, time.Second, time.Millisecond, time.Second)
			require.NoError(t, err)
			require.Equal(t, "cat /etc/rancher/k3s/k3s.yaml", <-commands)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			started := time.Now()
			err = provider.ExecutionRelay(ctx, true)
			require.Error(t, err)
			phase := <-commands
			if mode == "hang-open" {
				require.Equal(t, "blocked-session-open", phase)
			} else {
				require.Contains(t, phase, "systemctl start apvmrelay.service")
			}
			require.NotContains(t, err.Error(), "virtual machine not started")
			if mode == "empty" {
				require.ErrorContains(t, err, "acknowledgement")
			}
			require.NotContains(t, err.Error(), "rebuild/upgrade")
			require.Less(t, time.Since(started), time.Second)
			if mode == "hang-open" || mode == "hang-command" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			require.ErrorContains(t, provider.ExecutionRelay(context.Background(), false), "retained SSH transport unavailable")
			_, err = provider.kubeconfigSSH(context.Background(), address, cfg, time.Second, time.Millisecond, time.Second)
			require.Error(t, err)
			require.EqualValues(t, 1, dials.Load(), "poisoned owner cannot dial or authenticate again")
			require.NoError(t, provider.Stop(context.Background()))
		})
	}
}

func TestRetainedRelaySSHGenerationRejectsLatePublication(t *testing.T) {
	provider := New(desktop.VMConfig{RetainExecutionSSH: true})
	generation := provider.relayGeneration()
	require.NoError(t, provider.Stop(context.Background()))
	left, right := net.Pipe()
	defer right.Close()
	owner := &relaySSH{raw: left}
	err := provider.publishRelaySSH(generation, owner)
	require.Error(t, err)
	_ = right.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	_, err = right.Read(b[:])
	require.Error(t, err)
	require.Error(t, provider.ExecutionRelay(context.Background(), true))
}

func TestRetainedRelaySSHExplicitCancelAndPendingStop(t *testing.T) {
	for _, mode := range []string{"hang-open", "hang-command", "hang-fetch"} {
		t.Run(mode, func(t *testing.T) {
			address, cfg, commands, _ := relaySSHFixture(t, mode)
			provider := New(desktop.VMConfig{RetainExecutionSSH: true})
			var dials atomic.Int32
			provider.relayDial = func(ctx context.Context, addr string) (net.Conn, error) {
				dials.Add(1)
				return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			if mode == "hang-fetch" {
				go func() {
					_, err := provider.kubeconfigSSH(ctx, address, cfg, 10*time.Second, time.Millisecond, 10*time.Second)
					result <- err
				}()
				require.Equal(t, "cat /etc/rancher/k3s/k3s.yaml", <-commands)
				require.NoError(t, provider.Stop(context.Background()))
			} else {
				_, err := provider.kubeconfigSSH(ctx, address, cfg, time.Second, time.Millisecond, time.Second)
				require.NoError(t, err)
				<-commands
				go func() { result <- provider.ExecutionRelay(ctx, true) }()
				<-commands // blocked NewSession or actual relay exec reached
				cancel()
			}
			select {
			case err := <-result:
				require.Error(t, err)
				if mode != "hang-fetch" {
					require.ErrorIs(t, err, context.Canceled)
				}
			case <-time.After(time.Second):
				t.Fatal("cancellation/Stop did not interrupt SSH operation")
			}
			require.EqualValues(t, 1, dials.Load())
			require.NoError(t, provider.Stop(context.Background()))
		})
	}
}

func TestRetainedRelaySSHEmptyFetchRetriesSameAuthentication(t *testing.T) {
	address, cfg, commands, auth := relaySSHFixture(t, "empty-fetch-first")
	provider := New(desktop.VMConfig{RetainExecutionSSH: true})
	_, err := provider.kubeconfigSSH(context.Background(), address, cfg, time.Second, time.Millisecond, time.Second)
	require.NoError(t, err)
	require.Equal(t, "cat /etc/rancher/k3s/k3s.yaml", <-commands)
	require.Equal(t, "cat /etc/rancher/k3s/k3s.yaml", <-commands)
	require.EqualValues(t, 1, auth.Load())
	require.NoError(t, provider.Stop(context.Background()))
}

func TestRetainedRelaySSHOptOutRetriesAndClosesEachFetch(t *testing.T) {
	signer, _ := generateTestSSHKeypair(t)
	serverCfg := newTestServerConfig(t, signer.PublicKey())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	done := make(chan struct{})
	var attempts atomic.Int32
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			attempts.Add(1)
			var out []byte
			if i == 1 {
				out = []byte("apiVersion: v1\n")
			}
			serveKubeconfigOnce(conn, serverCfg, out, 0)
			_ = conn.Close()
		}
	}()
	provider := New(desktop.VMConfig{})
	cfg := &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey()}
	raw, err := provider.kubeconfigSSH(context.Background(), listener.Addr().String(), cfg, 2*time.Second, time.Millisecond, time.Second)
	require.NoError(t, err)
	require.Equal(t, "apiVersion: v1\n", string(raw))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("opt-out fetch did not close authenticated connections")
	}
	require.EqualValues(t, 2, attempts.Load())
	require.Nil(t, provider.relay)
	require.Nil(t, provider.relayPending)
}

type relayCloseCounter struct {
	net.Conn
	count *atomic.Int32
}

func (c *relayCloseCounter) Close() error { c.count.Add(1); return c.Conn.Close() }

func TestRetainedRelaySSHCloseOnceAndNewGeneration(t *testing.T) {
	provider := New(desktop.VMConfig{RetainExecutionSSH: true})
	var rawCloses, dials atomic.Int32
	provider.relayDial = func(ctx context.Context, addr string) (net.Conn, error) {
		dials.Add(1)
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		return &relayCloseCounter{Conn: conn, count: &rawCloses}, nil
	}
	for generation := 0; generation < 2; generation++ {
		address, cfg, _, _ := relaySSHFixture(t, "")
		_, err := provider.kubeconfigSSH(context.Background(), address, cfg, time.Second, time.Millisecond, time.Second)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, provider.ExecutionRelay(ctx, true))
		cancel()
		require.NoError(t, provider.ExecutionRelay(context.Background(), false))
		require.NoError(t, provider.Stop(context.Background()))
		require.NoError(t, provider.Stop(context.Background()))
		require.EqualValues(t, generation+1, rawCloses.Load(), "SDK and owner release each raw connection once")
	}
	require.EqualValues(t, 2, dials.Load(), "one explicit acquisition per generation")
}
