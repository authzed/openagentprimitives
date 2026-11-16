package portforward

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream"
	streamspdy "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
)

const spdyPingPeriod = 5 * time.Second

// ownedSPDYTransport retains the raw socket across the SDK's HTTP upgrade.
// The SDK RoundTrip/NewConnection pair does not close it on a rejected upgrade.
// ForwardPorts' owner closes this transport before publishing its final result.
// A late Dial result is also closed if Start has already returned cancellation.
// This transport is used for one upgrade request, like the SDK's round tripper.
type ownedSPDYTransport struct {
	*streamspdy.SpdyRoundTripper
	ctx     context.Context
	dialRaw func(*http.Request) (net.Conn, error)
	mu      sync.Mutex
	closed  bool
	raw     *closeOnceConn
	stream  net.Conn
}

func newOwnedSPDYTransport(ctx context.Context, cfg *rest.Config) (http.RoundTripper, *ownedSPDYTransport, error) {
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, nil, err
	}
	proxy := http.ProxyFromEnvironment
	if cfg.Proxy != nil {
		proxy = cfg.Proxy
	}
	sdk, err := streamspdy.NewRoundTripperWithConfig(streamspdy.RoundTripperConfig{TLS: tlsConfig, Proxier: proxy, PingPeriod: spdyPingPeriod})
	if err != nil {
		return nil, nil, err
	}
	owner := &ownedSPDYTransport{SpdyRoundTripper: sdk, ctx: ctx, dialRaw: sdk.Dial}
	wrapped, err := rest.HTTPWrappersForConfig(cfg, owner)
	if err != nil {
		return nil, nil, err
	}
	return wrapped, owner, nil
}

func (t *ownedSPDYTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// net/http may follow a redirect with another request. Its Body.Close
	// releases response bytes, not the previous SDK-dialed raw connection.
	t.mu.Lock()
	previous, closed := t.raw, t.closed
	t.mu.Unlock()
	if closed {
		return nil, net.ErrClosed
	}
	if previous != nil {
		if err := previous.Close(); err != nil {
			return nil, err
		}
	}
	req = req.Clone(t.ctx)
	req.Header.Add(httpstream.HeaderConnection, httpstream.HeaderUpgrade)
	req.Header.Add(httpstream.HeaderUpgrade, streamspdy.HeaderSpdy31)
	// Public Dial preserves the SDK's TLS verification, proxy selection and
	// request writing, after the REST authentication wrappers have run.
	conn, err := t.dialRaw(req)
	if err != nil {
		return nil, err
	}
	raw := &closeOnceConn{Conn: conn}
	reader := bufio.NewReader(raw)
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.Join(net.ErrClosed, raw.Close())
	}
	t.raw = raw
	// ReadResponse may buffer early SPDY frames as well as the HTTP headers.
	// Hand the same reader to the successful stream instead of dropping bytes.
	t.stream = &bufferedSPDYConn{Conn: raw, reader: reader}
	t.mu.Unlock()
	return http.ReadResponse(reader, req)
}

func (t *ownedSPDYTransport) NewConnection(resp *http.Response) (httpstream.Connection, error) {
	// Match the SDK's actual upgrade validation. Delegate rejected responses to
	// its parser to retain the precise error-body and Status message formatting.
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.Contains(strings.ToLower(resp.Header.Get(httpstream.HeaderConnection)), strings.ToLower(httpstream.HeaderUpgrade)) ||
		!strings.Contains(strings.ToLower(resp.Header.Get(httpstream.HeaderUpgrade)), strings.ToLower(streamspdy.HeaderSpdy31)) {
		return t.SpdyRoundTripper.NewConnection(resp)
	}
	return streamspdy.NewClientConnectionWithPings(t.stream, spdyPingPeriod)
}

func (t *ownedSPDYTransport) Close() error {
	t.mu.Lock()
	t.closed = true
	raw := t.raw
	t.mu.Unlock()
	if raw != nil {
		return raw.Close()
	}
	return nil
}

type closeOnceConn struct {
	net.Conn
	once sync.Once
	err  error
}

func (c *closeOnceConn) Close() error {
	c.once.Do(func() { c.err = c.Conn.Close() })
	return c.err
}

type bufferedSPDYConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedSPDYConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
