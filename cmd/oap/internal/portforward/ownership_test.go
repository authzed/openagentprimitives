package portforward

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	streamspdy "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
	clientspdy "k8s.io/client-go/transport/spdy"
)

func ownershipAPI(t *testing.T, upgrade http.HandlerFunc) (*rest.Config, func()) {
	t.Helper()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Errorf("missing auth wrapper")
		}
		if strings.HasSuffix(r.URL.Path, "/pods") {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(corev1.PodList{Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "owned-spicedb"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}}}); err != nil {
				t.Errorf("pod list: %v", err)
			}
			return
		}
		upgrade(w, r)
	}))
	cfg := &rest.Config{Host: api.URL, BearerToken: "synthetic-token", TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})}}
	return cfg, api.Close
}

func startOwnershipForward(t *testing.T, ctx context.Context, cfg *rest.Config) (*PortForwarder, error) {
	t.Helper()
	pf, err := New(cfg, "system", "spicedb", "app=spicedb", 50051, 0)
	require.NoError(t, err)
	return pf, pf.Start(ctx, io.Discard)
}

// A keep-alive response must release its raw socket before the caller can
// retry. Disable finalization's GC trigger: collection cannot rescue ownership.
func TestStartCompletedRejectedUpgradeClosesRawConnection(t *testing.T) {
	previousGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGC)
	for _, code := range []int{502, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			closed := make(chan error, 2)
			var upgraded atomic.Int32
			cfg, stop := ownershipAPI(t, func(w http.ResponseWriter, r *http.Request) {
				upgraded.Add(1)
				conn, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					closed <- err
					return
				}
				defer conn.Close()
				body := fmt.Sprintf("error dialing backend: proxy error from 127.0.0.1:6443 while dialing 192.0.2.2:10250, code %d: %d %s", code, code, http.StatusText(code))
				_, err = fmt.Fprintf(rw, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\nConnection: keep-alive\r\n\r\n%s", code, http.StatusText(code), len(body), body)
				if err == nil {
					err = rw.Flush()
				}
				if err != nil {
					closed <- err
					return
				}
				if err = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
					closed <- err
					return
				}
				var b [1]byte
				_, err = conn.Read(b[:])
				closed <- err
			})
			defer stop()
			var clientCloses atomic.Int32
			cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
				if owner, ok := rt.(*ownedSPDYTransport); ok {
					sdkDial := owner.dialRaw
					owner.dialRaw = func(req *http.Request) (net.Conn, error) {
						raw, err := sdkDial(req)
						if err != nil {
							return nil, err
						}
						return &ownershipCountingConn{Conn: raw, total: &clientCloses}, nil
					}
				}
				return rt
			}
			for attempt := 0; attempt < 2; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, err := startOwnershipForward(t, ctx, cfg)
				cancel()
				require.ErrorContains(t, err, "error upgrading connection: unable to upgrade connection: error dialing backend:")
				require.EqualValues(t, attempt+1, clientCloses.Load(), "raw client Close completed before Start returned")
				select {
				case err := <-closed:
					require.ErrorIs(t, err, io.EOF, "raw socket must close before next attempt without GC")
				case <-time.After(time.Second):
					t.Fatal("failed raw connection still open")
				}
				require.EqualValues(t, attempt+1, upgraded.Load())
			}
		})
	}
}

func TestStartSuccessfulSPDYSurvivesStartupContextAndStops(t *testing.T) {
	closed := make(chan struct{})
	cfg, stop := ownershipAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := httpstream.Handshake(r, w, []string{"portforward.k8s.io"}); err != nil {
			t.Errorf("negotiate: %v", err)
			return
		}
		conn := streamspdy.NewResponseUpgrader().UpgradeResponse(w, r, func(stream httpstream.Stream, replySent <-chan struct{}) error {
			go func() {
				<-replySent
				defer stream.Close()
				switch stream.Headers().Get(corev1.StreamType) {
				case corev1.StreamTypeError: // empty error stream
				case corev1.StreamTypeData:
					var input [4]byte
					if _, err := io.ReadFull(stream, input[:]); err != nil {
						return
					}
					if string(input[:]) != "ping" {
						t.Errorf("unexpected payload %q", input)
					}
					if _, err := stream.Write([]byte("pong")); err != nil {
						t.Errorf("stream write: %v", err)
					}
				}
			}()
			return nil
		})
		if conn == nil {
			t.Error("real SPDY upgrade failed")
			return
		}
		defer conn.Close()
		<-conn.CloseChan()
		close(closed)
	})
	defer stop()
	proxyURL, connects, stopProxy := ownershipProxy(t, cfg.Host)
	defer stopProxy()
	var proxies, wrapperFactories, wrapperRequests atomic.Int32
	cfg.Proxy = func(*http.Request) (*url.URL, error) { proxies.Add(1); return proxyURL, nil }
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		wrapperFactories.Add(1)
		return ownershipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			wrapperRequests.Add(1)
			return rt.RoundTrip(req)
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pf, err := startOwnershipForward(t, ctx, cfg)
	require.NoError(t, err)
	defer pf.Stop()
	cancel() // readiness context must not shorten the live forward
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", pf.LocalPort()), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	var reply [4]byte
	_, err = io.ReadFull(conn, reply[:])
	require.NoError(t, err)
	require.Equal(t, "pong", string(reply[:]))
	require.Positive(t, proxies.Load(), "configured proxy function preserved")
	require.EqualValues(t, 2, connects.Load(), "pods API and SPDY both traverse configured CONNECT proxy")
	require.EqualValues(t, 2, wrapperFactories.Load(), "REST wrappers constructed once per ordinary and SPDY transport")
	require.EqualValues(t, 2, wrapperRequests.Load(), "REST wrappers run once per API/upgrade request")
	pf.Stop()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("successful raw connection not closed by Stop")
	}
	select {
	case err := <-pf.Done():
		require.True(t, err == nil || errors.Is(err, net.ErrClosed), "forward shutdown: %v", err)
	case <-time.After(time.Second):
		t.Fatal("forward did not finish")
	}
}

func TestStartCancellationClosesKnownHandshakeConnection(t *testing.T) {
	entered := make(chan struct{})
	closed := make(chan error, 1)
	cfg, stop := ownershipAPI(t, func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		close(entered)
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			closed <- err
			return
		}
		var b [1]byte
		_, err = conn.Read(b[:])
		closed <- err
	})
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pf, err := New(cfg, "system", "spicedb", "app=spicedb", 50051, 0)
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() { result <- pf.Start(ctx, io.Discard) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("handshake did not start")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("Start did not honor cancellation")
	}
	select {
	case err := <-closed:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(time.Second):
		t.Fatal("known raw handshake connection not closed")
	}
	select {
	case <-pf.done:
	case <-time.After(time.Second):
		t.Fatal("forwarding goroutine did not exit")
	}
}

type ownershipCountingConn struct {
	net.Conn
	closes atomic.Int32
	total  *atomic.Int32
}

func (c *ownershipCountingConn) Close() error {
	c.closes.Add(1)
	if c.total != nil {
		c.total.Add(1)
	}
	return c.Conn.Close()
}

func TestOwnedSPDYClosesLateDialResultExactlyOnce(t *testing.T) {
	_, owner, err := newOwnedSPDYTransport(context.Background(), &rest.Config{})
	require.NoError(t, err)
	client, peer := net.Pipe()
	defer peer.Close()
	raw := &ownershipCountingConn{Conn: client}
	entered, release := make(chan struct{}), make(chan struct{})
	owner.dialRaw = func(*http.Request) (net.Conn, error) { close(entered); <-release; return raw, nil }
	req, err := http.NewRequest(http.MethodPost, "https://127.0.0.1/portforward", nil)
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() { _, err := owner.RoundTrip(req); result <- err }()
	<-entered
	require.NoError(t, owner.Close())
	require.NoError(t, owner.Close())
	close(release)
	select {
	case err := <-result:
		require.ErrorIs(t, err, net.ErrClosed)
	case <-time.After(time.Second):
		t.Fatal("late raw result was not rejected")
	}
	require.EqualValues(t, 1, raw.closes.Load())
	require.NoError(t, owner.Close())
	require.EqualValues(t, 1, raw.closes.Load())
	var b [1]byte
	_, err = peer.Read(b[:])
	require.ErrorIs(t, err, io.EOF)
}

func TestOwnedSPDYRejectsUntrustedTLS(t *testing.T) {
	var requests atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); http.Error(w, "unexpected", 500) }))
	defer api.Close()
	wrapped, owner, err := newOwnedSPDYTransport(context.Background(), &rest.Config{Host: api.URL})
	require.NoError(t, err)
	defer owner.Close()
	target, err := url.Parse(api.URL + "/portforward")
	require.NoError(t, err)
	dialer := clientspdy.NewDialer(owner, &http.Client{Transport: wrapped}, http.MethodPost, target)
	_, _, err = dialer.Dial("portforward.k8s.io")
	require.ErrorContains(t, err, "certificate")
	require.Zero(t, requests.Load(), "unverified TLS must not send HTTP credentials or upgrade")
}

func TestStartProtocolMismatchClosesSuccessfulUpgrade(t *testing.T) {
	closed := make(chan struct{})
	cfg, stop := ownershipAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpstream.HeaderProtocolVersion, "wrong-protocol")
		conn := streamspdy.NewResponseUpgrader().UpgradeResponse(w, r, httpstream.NoOpNewStreamHandler)
		if conn == nil {
			t.Error("SPDY upgrade failed")
			return
		}
		defer conn.Close()
		<-conn.CloseChan()
		close(closed)
	})
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := startOwnershipForward(t, ctx, cfg)
	require.ErrorContains(t, err, "unable to negotiate protocol")
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("mismatched successful upgrade not closed")
	}
}

func TestOwnedSPDYRedirectClosesPreviousRawConnection(t *testing.T) {
	previousGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGC)
	closed := make(chan error, 1)
	cfg, stop := ownershipAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/second" {
			select {
			case err := <-closed:
				if !errors.Is(err, io.EOF) {
					t.Errorf("redirect raw connection was not closed: %v", err)
				}
			case <-time.After(300 * time.Millisecond):
				t.Error("new request started before redirect raw connection was closed")
			}
			http.Error(w, "still booting", 502)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		_, err = rw.WriteString("HTTP/1.1 302 Found\r\nLocation: /second\r\nContent-Length: 0\r\nConnection: keep-alive\r\n\r\n")
		if err == nil {
			err = rw.Flush()
		}
		if err != nil {
			closed <- err
			return
		}
		if err = conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			closed <- err
			return
		}
		var b [1]byte
		_, err = conn.Read(b[:])
		closed <- err
	})
	defer stop()
	wrapped, owner, err := newOwnedSPDYTransport(context.Background(), cfg)
	require.NoError(t, err)
	defer owner.Close()
	target, err := url.Parse(cfg.Host + "/first")
	require.NoError(t, err)
	dialer := clientspdy.NewDialer(owner, &http.Client{Transport: wrapped}, http.MethodPost, target)
	_, _, err = dialer.Dial("portforward.k8s.io")
	require.ErrorContains(t, err, "still booting")
}

// This isolates read-ahead ownership; the successful-SPDY test separately
// exercises the real SDK upgrade and stream protocol.
func TestOwnedSPDYRetainsBufferedUpgradeBytes(t *testing.T) {
	_, owner, err := newOwnedSPDYTransport(context.Background(), &rest.Config{})
	require.NoError(t, err)
	defer owner.Close()
	client, peer := net.Pipe()
	defer peer.Close()
	owner.dialRaw = func(*http.Request) (net.Conn, error) { return client, nil }
	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(peer, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\n\r\nearly-bytes")
		sent <- err
	}()
	req, err := http.NewRequest(http.MethodPost, "https://127.0.0.1/portforward", nil)
	require.NoError(t, err)
	resp, err := owner.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.NoError(t, <-sent)
	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Second)))
	var got [11]byte
	_, err = io.ReadFull(owner.stream, got[:])
	require.NoError(t, err)
	require.Equal(t, "early-bytes", string(got[:]))
}

type ownershipRoundTripFunc func(*http.Request) (*http.Response, error)

func (f ownershipRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func ownershipProxy(t *testing.T, targetURL string) (*url.URL, *atomic.Int32, func()) {
	t.Helper()
	target, err := url.Parse(targetURL)
	require.NoError(t, err)
	connects := &atomic.Int32{}
	var tunnelWG sync.WaitGroup
	tunnels := make(chan net.Conn, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnelWG.Add(1)
		defer tunnelWG.Done()
		if r.Method != http.MethodConnect || r.Host != target.Host {
			t.Errorf("unexpected proxy target %s %s", r.Method, r.Host)
			http.Error(w, "unexpected target", 403)
			return
		}
		upstream, err := net.DialTimeout("tcp", target.Host, time.Second)
		if err != nil {
			t.Errorf("proxy dial: %v", err)
			http.Error(w, "dial failed", 502)
			return
		}
		defer upstream.Close()
		tunnels <- upstream
		client, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("proxy hijack: %v", err)
			return
		}
		defer client.Close()
		tunnels <- client
		if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Errorf("proxy deadline: %v", err)
			return
		}
		if err := upstream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Errorf("proxy deadline: %v", err)
			return
		}
		connects.Add(1)
		if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Errorf("proxy response: %v", err)
			return
		}
		if err := rw.Flush(); err != nil {
			t.Errorf("proxy flush: %v", err)
			return
		}
		done := make(chan struct{})
		go func() {
			// Closing either tunnel endpoint is the expected end of these copies.
			_, _ = io.Copy(upstream, rw)
			_ = upstream.Close()
			close(done)
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		<-done
	}))
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	return proxyURL, connects, func() {
		proxy.Close()
		for {
			select {
			case conn := <-tunnels:
				_ = conn.Close()
			default:
				tunnelWG.Wait()
				return
			}
		}
	}
}
