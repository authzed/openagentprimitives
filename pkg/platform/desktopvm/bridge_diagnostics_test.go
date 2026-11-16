package desktopvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"github.com/stretchr/testify/require"
)

type diagnosticLogBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *diagnosticLogBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}
func (b *diagnosticLogBuffer) text() string { b.Lock(); defer b.Unlock(); return b.Buffer.String() }

type diagnosticGuestProvider struct {
	*fakeProvider
	mode    string
	samples atomic.Int32
	sampled chan struct{}
	once    sync.Once
}

func (p *diagnosticGuestProvider) ObserveGuestTransport(o Ownership) GuestTransportDiagnostics {
	p.samples.Add(1)
	p.once.Do(func() { close(p.sampled) })
	return GuestTransportDiagnostics{SampleTimeKnown: true, SampledUnixNano: time.Now().UnixNano(), ToGuest: GuestTransportDirection{Bytes: 17}}
}
func (p *diagnosticGuestProvider) Guest(ctx context.Context, o Ownership) (io.ReadWriteCloser, error) {
	select {
	case <-p.sampled:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.mode == "acquire" {
		return nil, errors.New("private-error-secret")
	}
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		var header [6]byte
		if _, e := io.ReadFull(b, header[:]); e != nil {
			return
		}
		if p.mode == "health" {
			return
		}
		if _, e := b.Write([]byte{1, 12, 0, 0, 0, 0}); e != nil {
			return
		}
		// Receive exec header and payload, then disconnect before a result.
		if _, e := io.ReadFull(b, header[:]); e != nil {
			return
		}
		n := int(header[2])<<24 | int(header[3])<<16 | int(header[4])<<8 | int(header[5])
		_, _ = io.CopyN(io.Discard, b, int64(n))
	}()
	return a, nil
}

// Removing the error-path capture would lose protocol/native state on cleanup.
func TestBridgeGuestFailureDiagnosticBeforeCleanup(t *testing.T) {
	for _, mode := range []string{"acquire", "health", "exec"} {
		t.Run(mode, func(t *testing.T) {
			logBuffer := new(diagnosticLogBuffer)
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(logBuffer, nil)))
			defer slog.SetDefault(old)
			b, p, _, r, key, _ := setup(t)
			guest := &diagnosticGuestProvider{fakeProvider: p, mode: mode, sampled: make(chan struct{})}
			b.cfg.Provider = guest
			h := authorize(t, b, r, key, 1)
			_, err := b.Ensure(context.Background(), r)
			require.NoError(t, err)
			identity, err := NewBridgeIdentity()
			require.NoError(t, err)
			authority, err := NewBridgeAuthority("install", identity)
			require.NoError(t, err)
			bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: authority, Profile: Profile{ManifestSHA256: strings.Repeat("a", 64)}})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err = bridge.boundGuest(ctx, h)
			if mode == "exec" {
				require.NoError(t, err)
				_, err = bridge.call(ctx, "/exec", BridgeRequest{Handle: h, Scope: r.Scope, Command: []string{"private-command-secret"}})
			}
			require.Error(t, err)
			// The log must already exist before closeGuest can retire client/observer.
			before := logBuffer.text()
			require.Contains(t, before, "Desktop guest protocol failure")
			require.NotContains(t, before, "private-")
			require.NoError(t, bridge.closeGuest(h))
			// A repeated failure/close must not duplicate the single binding diagnostic.
			_, _ = bridge.boundGuest(ctx, h)
			require.NoError(t, bridge.closeGuest(h))
			require.Equal(t, 1, strings.Count(logBuffer.text(), "Desktop guest protocol failure"))
			var record struct {
				Diagnostic struct {
					Stage    uint8
					Protocol vmguest.ProtocolProgress
					Native   GuestTransportDiagnostics
				}
			}
			require.NoError(t, json.Unmarshal([]byte(before), &record))
			require.Equal(t, uint64(17), record.Diagnostic.Native.ToGuest.Bytes)
			switch mode {
			case "health":
				require.Equal(t, vmguest.ProtocolHealth, record.Diagnostic.Protocol.Operation)
				require.Equal(t, vmguest.FailureEOF, record.Diagnostic.Protocol.Terminal)
			case "exec":
				require.Equal(t, vmguest.ProtocolExec, record.Diagnostic.Protocol.Operation)
				require.False(t, record.Diagnostic.Protocol.ExitReceived)
			}
			require.Positive(t, guest.samples.Load())
		})
	}
}

// A cancelled binding must positively join its passive sampler before retirement.
func TestGuestDiagnosticObserverJoinsBeforeRetirement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	d := startGuestDiagnostics(ctx, func() GuestTransportDiagnostics {
		close(entered)
		<-release
		return GuestTransportDiagnostics{Pending: true}
	})
	<-entered
	cancel()
	// join must not claim retirement while the current passive observation runs.
	joined := make(chan struct{})
	go func() { d.join(); close(joined) }()
	select {
	case <-joined:
		close(release)
		t.Fatal("observer claimed retirement before observation returned")
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("observer did not join")
	}
	select {
	case <-d.done:
	default:
		t.Fatal("observer still active after join")
	}
}
