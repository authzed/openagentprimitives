//go:build desktopvm && darwin && arm64 && cgo

package vz

import (
	"testing"
	"time"

	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGuestTransportProjectionFreshnessAndLegacyWorker(t *testing.T) {
	now := time.Unix(10, 0)
	for _, tc := range []struct {
		name         string
		sample       int64
		age          int64
		known, stale bool
	}{
		{"legacy worker: timestamp unknown and stale", 0, 0, false, true},
		{"negative timestamp: unknown and stale", -1, 0, false, true},
		{"recent sample: known and fresh", 9_500_000_000, 500_000_000, true, false},
		{"old cached sample: known and stale", 7_000_000_000, 3_000_000_000, true, true},
		{"future wall time: age clamped and stale", 11_000_000_000, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := projectGuestTransport(TransportObservation{Snapshot: TransportSnapshot{Version: 1, SampledUnixNano: tc.sample}}, now)
			assert.Equal(t, tc.known, got.SampleTimeKnown)
			assert.Equal(t, tc.stale, got.Stale)
			assert.Equal(t, tc.age, got.AgeNanos)
		})
	}
}

func TestGuestTransportProjectionPreservesFixedCachedEvidence(t *testing.T) {
	got := projectGuestTransport(TransportObservation{Pending: true, Unavailable: true, Snapshot: TransportSnapshot{
		Version: 1, SampledUnixNano: 8_000_000_000, ConnectAttempts: 3, ConnectedUnixNano: 7,
		ConnectError: TransportTimeout, FDConversion: TransportOK,
		ToGuest:   TransportDirection{Bytes: 6, StartedUnixNano: 2, CompletedUnixNano: 3, Error: TransportClosed},
		FromGuest: TransportDirection{Bytes: 4, StartedUnixNano: 5, CompletedUnixNano: 6, Error: TransportIO},
	}}, time.Unix(10, 0))
	assert.Equal(t, host.GuestTransportDiagnostics{
		Pending: true, Unavailable: true, SampleTimeKnown: true, SampledUnixNano: 8_000_000_000, AgeNanos: 2_000_000_000,
		ConnectAttempts: 3, ConnectedUnixNano: 7, ConnectError: 2, FDConversion: 1,
		ToGuest:   host.GuestTransportDirection{Bytes: 6, StartedUnixNano: 2, CompletedUnixNano: 3, Error: 3},
		FromGuest: host.GuestTransportDirection{Bytes: 4, StartedUnixNano: 5, CompletedUnixNano: 6, Error: 5},
	}, got)
}

func TestGuestTransportObservationExactOwnershipAndCachedPending(t *testing.T) {
	own := host.Ownership{Handle: "transport-fixture", Token: "synthetic", Directory: "/synthetic-owned"}
	pr := &proxy{ownership: own}
	// An outstanding fetch must return the same last sample immediately, without
	// touching this nil RPC client or starting a second fetch.
	pr.transport.pending = true
	pr.transport.last = TransportSnapshot{Version: 1, SampledUnixNano: time.Now().Add(-3 * time.Second).UnixNano(), ConnectAttempts: 4}
	p := &Provider{clients: map[host.Handle]*proxy{own.Handle: pr}}
	for _, change := range []func(*host.Ownership){
		func(o *host.Ownership) { o.Handle = "other" },
		func(o *host.Ownership) { o.Token = "other" },
		func(o *host.Ownership) { o.Directory = "/other" },
	} {
		wrong := own
		change(&wrong)
		got := p.ObserveGuestTransport(wrong)
		assert.True(t, got.Unavailable)
		assert.Zero(t, got.ConnectAttempts)
		assert.False(t, got.Pending)
	}
	done := make(chan host.GuestTransportDiagnostics, 1)
	go func() { done <- p.ObserveGuestTransport(own) }()
	select {
	case got := <-done:
		assert.True(t, got.Pending)
		assert.True(t, got.Stale)
		assert.True(t, got.SampleTimeKnown)
		assert.Equal(t, uint64(4), got.ConnectAttempts)
	case <-time.After(time.Second):
		t.Fatal("cached observation waited for outstanding IO")
	}
	pr.transport.pending = false
	pr.transport.unavailable = true
	got := p.ObserveGuestTransport(own)
	assert.True(t, got.Unavailable)
	assert.False(t, got.Pending)
	assert.Equal(t, uint64(4), got.ConnectAttempts)
}

func TestGuestTransportSnapshotSamplesActualCounterReadTime(t *testing.T) {
	var observation transportObservation
	observation.attempts.Store(2)
	before := time.Now().UnixNano()
	got := observation.snapshot()
	after := time.Now().UnixNano()
	require.Positive(t, got.SampledUnixNano)
	assert.GreaterOrEqual(t, got.SampledUnixNano, before)
	assert.LessOrEqual(t, got.SampledUnixNano, after)
	assert.Equal(t, uint64(2), got.ConnectAttempts)
}
