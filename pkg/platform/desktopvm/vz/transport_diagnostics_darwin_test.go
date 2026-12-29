//go:build desktopvm && darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	apple "github.com/Code-Hex/vz/v3"
	"io"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
)

type diagnosticWriter struct {
	n                int
	err              error
	entered, release chan struct{}
}

func (w diagnosticWriter) Write([]byte) (int, error) {
	if w.entered != nil {
		close(w.entered)
		<-w.release
	}
	return w.n, w.err
}

// These tests catch counting intended bytes, losing the original error, and
// holding an observation lock across blocked forwarding.
func TestTransportDiagnosticsPartialAndBlockedWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		err  error
	}{
		{"partial with error", 2, io.ErrClosedPipe}, {"complete", 6, nil}, {"zero with error", 0, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o transportObservation
			w := transportCountingWriter{dst: diagnosticWriter{n: tc.n, err: tc.err}, direction: &o.toGuest}
			n, err := w.Write([]byte("Health"))
			require.Equal(t, tc.n, n)
			require.Equal(t, tc.err, err)
			require.Equal(t, uint64(tc.n), o.snapshot().ToGuest.Bytes)
		})
	}
	var o transportObservation
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (transportCountingWriter{diagnosticWriter{6, nil, entered, release}, &o.toGuest}).Write([]byte("Health"))
	}()
	<-entered
	snapshots := make(chan TransportSnapshot, 1)
	go func() { snapshots <- o.snapshot() }()
	select {
	case s := <-snapshots:
		require.Zero(t, s.ToGuest.Bytes)
	case <-time.After(time.Second):
		t.Fatal("snapshot waited for blocked Write")
	}
	close(release)
	<-done
	require.Equal(t, uint64(6), o.snapshot().ToGuest.Bytes)
}

// Connect in progress differs from six bytes actually forwarded with no reply.
func TestTransportDiagnosticsDistinguishNoResponseBoundaries(t *testing.T) {
	var o transportObservation
	o.connectAttempt()
	s := o.snapshot()
	require.Equal(t, uint64(1), s.ConnectAttempts)
	require.Zero(t, s.ConnectedUnixNano)
	o.connectResult(context.DeadlineExceeded)
	require.Equal(t, TransportTimeout, o.snapshot().ConnectError)
	o.connectAttempt()
	o.connectResult(nil)
	o.fdResult(nil)
	o.toGuest.started.Store(time.Now().UnixNano())
	o.fromGuest.started.Store(time.Now().UnixNano())
	_, err := (transportCountingWriter{diagnosticWriter{n: 6}, &o.toGuest}).Write([]byte("Health"))
	require.NoError(t, err)
	s = o.snapshot()
	require.Positive(t, s.ConnectedUnixNano)
	require.Equal(t, TransportOK, s.FDConversion)
	require.Equal(t, uint64(6), s.ToGuest.Bytes)
	require.Zero(t, s.FromGuest.Bytes)
	require.Zero(t, s.FromGuest.CompletedUnixNano)
	o.fromGuest.complete(io.ErrClosedPipe)
	require.Equal(t, TransportClosed, o.snapshot().FromGuest.Error)
}

func TestTransportDiagnosticsOwnershipAndOldWorkerUnavailable(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("Supervisor", &legacyTransportRPC{}))
	go server.ServeConn(b)
	c := rpc.NewClient(a)
	defer c.Close()
	own := host.Ownership{Handle: "fixture", Token: "synthetic", Directory: "/synthetic"}
	p := &Provider{clients: map[host.Handle]*proxy{own.Handle: {ownership: own, client: c}}}
	wrong := own
	wrong.Token = "other"
	s := p.AcceptanceObserveTransport(wrong)
	require.True(t, s.Unavailable)
	require.False(t, s.Pending)
	deadline := time.Now().Add(time.Second)
	for {
		s = p.AcceptanceObserveTransport(own)
		if s.Unavailable && !s.Pending {
			break
		}
		require.True(t, time.Now().Before(deadline))
		time.Sleep(time.Millisecond)
	}
	require.Zero(t, s.Snapshot.Version)
}

type legacyTransportRPC struct{}

func (*legacyTransportRPC) Ping(Empty, *Empty) error { return nil }

// A blocked Client.Go control write must never block observation or spawn an
// unbounded number of writes. Cleanup does not need to drain this observation.
func TestTransportDiagnosticsBlockedRPCSingleflight(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := rpc.NewClient(a)
	defer c.Close()
	own := host.Ownership{Handle: "fixture", Token: "synthetic"}
	pr := &proxy{ownership: own, client: c}
	p := &Provider{clients: map[host.Handle]*proxy{own.Handle: pr}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			s := p.AcceptanceObserveTransport(own)
			if !s.Pending {
				t.Error("blocked RPC must stay pending")
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("observation blocked on control write")
	}
	require.True(t, pr.transport.pending)
}

func TestTransportDiagnosticsFixedErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want TransportError
	}{
		{nil, TransportOK}, {context.Canceled, TransportCanceled}, {context.DeadlineExceeded, TransportTimeout}, {io.EOF, TransportClosed}, {errors.New("secret arbitrary error text"), TransportIO},
	} {
		require.Equal(t, tc.want, transportError(tc.err))
	}
}

// Console is untrusted. Only canonical fixed records survive; oversized,
// duplicated, unknown and injected records must not be persisted.
func TestGuestStartupDiagnosticsFilterAndBound(t *testing.T) {
	good := "APVMUNIT 1 0 guest failed failed exit-code 17\n"
	for _, tc := range []struct {
		name, input string
		count       int
		dropped     bool
	}{
		{"valid with unrelated banner", "Ubuntu login\n" + good, 1, false},
		{"serial TTY CRLF", "Ubuntu login\r\n\r\n" + strings.ReplaceAll(good, "\n", "\r\n"), 1, false},
		{"embedded CR", "APVMUNIT 1 0 guest failed failed exit-code 1\r7\r\n", 0, false},
		{"repeated terminal CR", strings.TrimSuffix(good, "\n") + "\r\r\n", 0, false},
		{"injected state", "APVMUNIT 1 0 guest SECRET failed exit-code 17\n", 0, false},
		{"dynamic unit", "APVMUNIT 1 0 apvmguest@secret failed failed exit-code 17\n", 0, false},
		{"bad number", "APVMUNIT 1 0 guest failed failed exit-code 999\n", 0, false},
		{"duplicate flood", strings.Repeat(good, 2000), 1, true},
		{"oversized prefix", strings.Repeat("x", 65536) + "\n" + good, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := readGuestStartupRecords(strings.NewReader(tc.input))
			require.NoError(t, err)
			require.Equal(t, tc.count, s.Count)
			require.Equal(t, tc.dropped, s.Dropped)
			if s.Count > 0 {
				require.Equal(t, "guest", s.Records[0].Unit)
				require.Equal(t, 17, s.Records[0].ExitStatus)
			}
		})
	}
}
func TestGuestStartupDiagnosticsOwnedFileChecks(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	own := host.Ownership{Directory: dir, Handle: "fixture", Token: "synthetic"}
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: own}))
	path := filepath.Join(dir, "console.log")
	require.NoError(t, os.WriteFile(path, []byte("APVMUNIT 1 0 docker active running success 0\n"), 0600))
	s, err := readOwnedGuestStartup(own)
	require.NoError(t, err)
	require.Equal(t, 1, s.Count)
	wrong := own
	wrong.Token = "other"
	_, err = readOwnedGuestStartup(wrong)
	require.Error(t, err)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink("/dev/null", path))
	_, err = readOwnedGuestStartup(own)
	require.Error(t, err)
}

func TestTransportDiagnosticsPreserveLastSnapshotAfterNestedFailure(t *testing.T) {
	var p transportPoll
	p.last = TransportSnapshot{Version: 1, ConnectAttempts: 3, HostStartup: HostStartupSnapshot{Version: 1, DiskMethod: HostDiskCopy}}
	p.upstreamPending = true
	p.poll(func() (TransportObservation, error) { return TransportObservation{}, io.ErrClosedPipe })
	deadline := time.Now().Add(time.Second)
	for {
		s := p.poll(func() (TransportObservation, error) {
			t.Error("unavailable worker was retried")
			return TransportObservation{}, nil
		})
		if s.Unavailable {
			require.False(t, s.Pending)
			require.Equal(t, uint64(3), s.Snapshot.ConnectAttempts)
			require.Equal(t, HostDiskCopy, s.Snapshot.HostStartup.DiskMethod)
			require.Equal(t, uint8(1), s.Snapshot.HostStartup.Version)
			break
		}
		require.True(t, time.Now().Before(deadline))
		time.Sleep(time.Millisecond)
	}
}

// The real binding can return NSError before a native connection, or typed Go
// conversion errors after its success callback. Generic IO must not merge them.
func TestTransportDiagnosticsConnectFailureOrigin(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want TransportConnectFailure
	}{
		{"no error", nil, TransportConnectFailure{}},
		{"native VZ", &apple.NSError{Domain: "VZErrorDomain", Code: 7, LocalizedDescription: "secret-description", UserInfo: "secret-info"}, TransportConnectFailure{Origin: TransportFailureNative, Operation: TransportOperationNativeConnect, Domain: TransportDomainVZ, NSErrorCode: 7}},
		{"wrapped native POSIX", fmt.Errorf("wrapped: %w", &apple.NSError{Domain: "NSPOSIXErrorDomain", Code: 61}), TransportConnectFailure{Origin: TransportFailureNative, Operation: TransportOperationNativeConnect, Domain: TransportDomainPOSIX, NSErrorCode: 61}},
		{"native Cocoa", &apple.NSError{Domain: "NSCocoaErrorDomain", Code: 42}, TransportConnectFailure{Origin: TransportFailureNative, Operation: TransportOperationNativeConnect, Domain: TransportDomainCocoa, NSErrorCode: 42}},
		{"unknown native domain", &apple.NSError{Domain: "secret-domain", Code: 11}, TransportConnectFailure{Origin: TransportFailureNative, Operation: TransportOperationNativeConnect, Domain: TransportDomainUnknown, NSErrorCode: 11}},
		{"wrapped owned duplicate", fmt.Errorf("wrapped: %w", &os.SyscallError{Syscall: "fcntl(F_DUPFD_CLOEXEC)", Err: syscall.EMFILE}), TransportConnectFailure{Origin: TransportFailureSyscall, Operation: TransportOperationOwnedDuplicate, Errno: uint64(syscall.EMFILE)}},
		{"net FileConn", &net.OpError{Op: "file", Net: "secret-network", Err: &os.SyscallError{Syscall: "dup", Err: syscall.EBADF}}, TransportConnectFailure{Origin: TransportFailureNet, Operation: TransportOperationFileConn, Errno: uint64(syscall.EBADF)}},
		{"unknown syscall operation", &os.SyscallError{Syscall: "secret-op", Err: syscall.EIO}, TransportConnectFailure{Origin: TransportFailureSyscall, Operation: TransportOperationOther, Errno: uint64(syscall.EIO)}},
		{"unknown net operation", &net.OpError{Op: "secret-op", Err: syscall.EIO}, TransportConnectFailure{Origin: TransportFailureNet, Operation: TransportOperationOther, Errno: uint64(syscall.EIO)}},
		{"other error", errors.New("secret-error"), TransportConnectFailure{Origin: TransportFailureOther, Operation: TransportOperationOther}},
		{"never formats error", unformattableDiagnosticError{}, TransportConnectFailure{Origin: TransportFailureOther, Operation: TransportOperationOther}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyConnectFailure(tc.err)
			require.Equal(t, tc.want, got)
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "secret")
		})
	}
}

type unformattableDiagnosticError struct{}

func (unformattableDiagnosticError) Error() string { panic("diagnostics must not format the error") }

func TestTransportDiagnosticsConnectFailureTupleCoherent(t *testing.T) {
	var o transportObservation
	native := &apple.NSError{Domain: "VZErrorDomain", Code: 7}
	duplicate := &os.SyscallError{Syscall: "fcntl(F_DUPFD_CLOEXEC)", Err: syscall.EMFILE}
	want := []TransportConnectFailure{
		{Origin: TransportFailureNative, Operation: TransportOperationNativeConnect, Domain: TransportDomainVZ, NSErrorCode: 7},
		{Origin: TransportFailureSyscall, Operation: TransportOperationOwnedDuplicate, Errno: uint64(syscall.EMFILE)},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			o.connectResult(native)
			o.connectResult(duplicate)
		}
	}()
	for range 1000 {
		f := o.snapshot().LastConnectFailure
		if f.UnixNano == 0 {
			continue
		}
		f.UnixNano = 0
		require.Contains(t, want, f, "fields from different errors must never mix")
	}
	<-done
	before := o.snapshot().LastConnectFailure
	require.Positive(t, before.UnixNano)
	o.connectResult(nil)
	require.Equal(t, before, o.snapshot().LastConnectFailure, "success must retain the explicitly last failure")
	require.Equal(t, TransportOK, o.snapshot().ConnectError)
}

// Counters describe only the existing bounded bytes and known marker, never raw
// serial text. A marker that is partial, buried, invalid or duplicated is visible.
func TestGuestStartupDiagnosticsConsoleCounters(t *testing.T) {
	good := "APVMUNIT 1 0 guest failed failed exit-code 17\n"
	for _, tc := range []struct {
		name, input                        string
		bytes, markers, rejected, accepted int
	}{
		{"empty", "", 0, 0, 0, 0},
		{"non-marker console", "boot\r\n", 6, 0, 0, 0},
		{"malformed marker", "APVMUNIT X\n", 11, 1, 1, 0},
		{"partial marker", "APVMUNIT ", 9, 1, 1, 0},
		{"buried marker", "boot APVMUNIT X\n", 16, 1, 1, 0},
		{"LF accepted", good, 46, 1, 0, 1},
		{"CRLF accepted", strings.ReplaceAll(good, "\n", "\r\n"), 47, 1, 0, 1},
		{"duplicate", good + good, 92, 2, 1, 1},
		{"read cap", strings.Repeat("x", 65536) + good, 65536, 0, 0, 0},
		{"marker cap", strings.Repeat("APVMUNIT ", 10000), 65536, 7281, 7281, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := readGuestStartupRecords(strings.NewReader(tc.input))
			require.NoError(t, err)
			require.Equal(t, tc.bytes, s.ConsoleBytes)
			require.Equal(t, tc.markers, s.MarkerCount)
			require.Equal(t, tc.rejected, s.NotAcceptedCount)
			require.Equal(t, tc.accepted, s.Count)
		})
	}
}
