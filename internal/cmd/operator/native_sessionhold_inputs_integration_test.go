//go:build integration && desktopvm && darwin && arm64 && cgo

package main

import (
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestNativeHoldExecutionBundleRequiresCompletePins(t *testing.T) {
	complete := map[string]string{
		"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR":  "/private/tmp/diagnostic/execution",
		"OAP_NATIVE_SESSIONHOLD_WORKER_SHA256":  strings.Repeat("a", 64),
		"OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256":   strings.Repeat("b", 64),
		"OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256": strings.Repeat("c", 64),
	}
	for _, tc := range []struct {
		name, key, value        string
		defaults, fail, missing bool
	}{
		{name: "unchanged default", defaults: true},
		{name: "explicit complete group"},
		{name: "empty explicit group", key: "OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", value: "", fail: true},
		{name: "missing member", key: "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", missing: true, fail: true},
		{name: "partial group", key: "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", value: "", fail: true},
		{name: "relative dir", key: "OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", value: "relative", fail: true},
		{name: "unclean dir", key: "OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", value: "/private/tmp/../elsewhere", fail: true},
		{name: "uppercase digest", key: "OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", value: strings.Repeat("A", 64), fail: true},
		{name: "short digest", key: "OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256", value: "abc", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			get := func(k string) (string, bool) {
				if tc.defaults {
					return "", false
				}
				if k == tc.key {
					if tc.missing {
						return "", false
					}
					return tc.value, true
				}
				v, ok := complete[k]
				return v, ok
			}
			b, err := parseHoldExecutionBundle(get)
			if tc.fail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.defaults {
				require.Equal(t, holdExecutionDir, b.Directory)
				require.Equal(t, holdImageHash, b.ImageSHA256)
				require.Equal(t, holdWorkerHash, b.WorkerSHA256)
				require.Equal(t, holdCatalogHash, b.CatalogSHA256)
			} else {
				require.Equal(t, "/private/tmp/diagnostic/execution", b.Directory)
				require.Equal(t, strings.Repeat("b", 64), b.ImageSHA256)
			}
		})
	}
}

func TestNativeHoldDiagnosticRetentionAfterCleanup(t *testing.T) {
	e := nativeHoldEvidence{}
	e.retainDiagnostics(native.TransportObservation{Snapshot: native.TransportSnapshot{Version: 1, ConnectAttempts: 3}}, native.GuestStartupObservation{Count: 1})
	e.retainDiagnostics(native.TransportObservation{Unavailable: true}, native.GuestStartupObservation{Unavailable: true})
	require.Equal(t, uint64(3), e.Transport.Snapshot.ConnectAttempts)
	require.True(t, e.Transport.Unavailable)
	require.Equal(t, 1, e.GuestStartup.Count)
	require.True(t, e.GuestStartup.Unavailable)
}

func TestNativeHoldDiagnosticRetentionCountZero(t *testing.T) {
	e := nativeHoldEvidence{}
	e.retainDiagnostics(native.TransportObservation{}, native.GuestStartupObservation{ConsoleBytes: 200, MarkerCount: 3, NotAcceptedCount: 3})
	for _, next := range []native.GuestStartupObservation{{Pending: true}, {Unavailable: true}} {
		e.retainDiagnostics(native.TransportObservation{Unavailable: true}, next)
		require.Zero(t, e.GuestStartup.Count)
		require.Equal(t, 200, e.GuestStartup.ConsoleBytes)
		require.Equal(t, 3, e.GuestStartup.MarkerCount)
		require.Equal(t, 3, e.GuestStartup.NotAcceptedCount)
		require.Equal(t, next.Pending, e.GuestStartup.Pending)
		require.Equal(t, next.Unavailable, e.GuestStartup.Unavailable)
	}
	// Completing a previously partial record may reduce rejection count. Preserve
	// whole samples by byte count rather than taking independent counter maxima.
	e.retainDiagnostics(native.TransportObservation{}, native.GuestStartupObservation{ConsoleBytes: 201, MarkerCount: 3, NotAcceptedCount: 2, Count: 1})
	require.Equal(t, 201, e.GuestStartup.ConsoleBytes)
	require.Equal(t, 2, e.GuestStartup.NotAcceptedCount)
	require.Equal(t, 1, e.GuestStartup.Count)
	require.False(t, e.GuestStartup.Unavailable)
}

// A legacy/cleanup transport sample must not erase a previously captured phase tuple.
func TestNativeHoldHostStartupRetention(t *testing.T) {
	phases := native.HostStartupSnapshot{Version: 1, DiskMethod: native.HostDiskCopy}
	phases.Phases[native.HostPhaseImageHashRead] = native.HostStartupPhaseObservation{StartedUnixNano: 11, CompletedUnixNano: 19, ElapsedNanos: 8, Completed: true}
	e := nativeHoldEvidence{}
	e.retainDiagnostics(native.TransportObservation{Snapshot: native.TransportSnapshot{Version: 1, HostStartup: phases}}, native.GuestStartupObservation{})
	e.retainDiagnostics(native.TransportObservation{Snapshot: native.TransportSnapshot{Version: 1}, Unavailable: true}, native.GuestStartupObservation{Unavailable: true})
	require.Equal(t, phases, e.Transport.Snapshot.HostStartup)
	require.True(t, e.Transport.Unavailable)
}

// Mixing retained arrays with a new counter tuple or read time falsely suggests
// those old records came from the newer read. Fallback must preserve one payload.
func TestNativeHoldDiagnosticRetentionCoherentProgress(t *testing.T) {
	old := native.GuestStartupObservation{ConsoleBytes: 200, MarkerCount: 3, NotAcceptedCount: 2, Count: 1, ProgressCount: 1, ProgressMarkerCount: 2, ProgressNotAcceptedCount: 1, LastSuccessfulReadUnixNano: 11}
	old.Records[0] = native.GuestStartupRecord{Round: 0, Unit: "guest"}
	old.Progress[0] = native.GuestStartupProgressRecord{Phase: "start", Round: 0, ElapsedMillis: 0, Status: "running"}
	for _, next := range []native.GuestStartupObservation{
		{Pending: true}, {Unavailable: true},
		{ConsoleBytes: 199, Count: 2, ProgressCount: 2, LastSuccessfulReadUnixNano: 22},
		{ConsoleBytes: 201, Count: 0, ProgressCount: 2, LastSuccessfulReadUnixNano: 22},
		{ConsoleBytes: 201, Count: 2, ProgressCount: 0, LastSuccessfulReadUnixNano: 22, Dropped: true, ProgressDropped: true},
	} {
		e := nativeHoldEvidence{GuestStartup: old}
		e.retainDiagnostics(native.TransportObservation{}, next)
		want := old
		want.Pending = next.Pending
		want.Unavailable = next.Unavailable
		want.Dropped = want.Dropped || next.Dropped
		want.ProgressDropped = want.ProgressDropped || next.ProgressDropped
		require.Equal(t, want, e.GuestStartup)
	}
	// Equal-content fresh successful reads remain fresh; old-image unit-only
	// observations still retain coherently through pending/unavailable cleanup.
	e := nativeHoldEvidence{GuestStartup: old}
	fresh := old
	fresh.LastSuccessfulReadUnixNano = 22
	e.retainDiagnostics(native.TransportObservation{}, fresh)
	require.Equal(t, fresh, e.GuestStartup)
	legacy := native.GuestStartupObservation{ConsoleBytes: 50, Count: 1, MarkerCount: 1, LastSuccessfulReadUnixNano: 33}
	e = nativeHoldEvidence{}
	e.retainDiagnostics(native.TransportObservation{}, legacy)
	e.retainDiagnostics(native.TransportObservation{}, native.GuestStartupObservation{Pending: true})
	legacy.Pending = true
	require.Equal(t, legacy, e.GuestStartup)
}

// Even an empty successful read has a host completion time worth preserving.
func TestNativeHoldDiagnosticRetentionEmptyRead(t *testing.T) {
	for _, next := range []native.GuestStartupObservation{{Pending: true}, {Unavailable: true}} {
		old := native.GuestStartupObservation{LastSuccessfulReadUnixNano: 11}
		e := nativeHoldEvidence{GuestStartup: old}
		e.retainDiagnostics(native.TransportObservation{}, next)
		old.Pending = next.Pending
		old.Unavailable = next.Unavailable
		require.Equal(t, old, e.GuestStartup)
	}
}
