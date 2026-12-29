//go:build darwin && arm64 && cgo

package vz

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// Removing any progress validation or sharing unit counters lets untrusted
// console text escape its independently bounded record stream.
func TestGuestStartupProgressCanonicalAndBounded(t *testing.T) {
	good := "APVMPROGRESS 1 round 0 -1 running\n"
	for _, tc := range []struct {
		name, input    string
		count, markers int
		dropped        bool
	}{
		{"valid unavailable clock", good, 1, 1, false},
		{"CRLF", strings.ReplaceAll(good, "\n", "\r\n"), 1, 1, false},
		{"repeated CR", strings.TrimSuffix(good, "\n") + "\r\r\n", 0, 1, false},
		{"partial", strings.TrimSuffix(good, "\n"), 0, 1, false},
		{"buried", "banner " + good, 0, 1, false},
		{"unknown version", strings.Replace(good, " 1 ", " 2 ", 1), 0, 1, false},
		{"bad phase", strings.Replace(good, "round", "SECRET", 1), 0, 1, false},
		{"bad round", strings.Replace(good, " 0 ", " 10 ", 1), 0, 1, false},
		{"noncanonical round", strings.Replace(good, " 0 ", " 00 ", 1), 0, 1, false},
		{"noncanonical elapsed", strings.Replace(good, " -1 ", " -01 ", 1), 0, 1, false},
		{"negative elapsed", strings.Replace(good, " -1 ", " -2 ", 1), 0, 1, false},
		{"elapsed high", strings.Replace(good, " -1 ", " 120001 ", 1), 0, 1, false},
		{"elapsed upper bound", strings.Replace(good, " -1 ", " 120000 ", 1), 1, 1, false},
		{"elapsed zero", strings.Replace(good, " -1 ", " 0 ", 1), 1, 1, false},
		{"elapsed plus", strings.Replace(good, " -1 ", " +1 ", 1), 0, 1, false},
		{"elapsed leading zero", strings.Replace(good, " -1 ", " 01 ", 1), 0, 1, false},
		{"elapsed overflow", strings.Replace(good, " -1 ", " 99999999999999999999 ", 1), 0, 1, false},
		{"bad status", strings.Replace(good, "running", "SECRET", 1), 0, 1, false},
		{"round terminal", strings.Replace(good, "running", "complete", 1), 0, 1, false},
		{"end running", strings.Replace(good, "round", "end", 1), 0, 1, false},
		{"start terminal", "APVMPROGRESS 1 start 0 0 complete\n", 0, 1, false},
		{"end complete", "APVMPROGRESS 1 end 9 100 complete\n", 1, 1, false},
		{"end terminated", "APVMPROGRESS 1 end 0 -1 terminated\n", 1, 1, false},
		{"end error", "APVMPROGRESS 1 end 3 22 error\n", 1, 1, false},
		{"duplicate flood", strings.Repeat(good, 100), 1, 100, true},
		{"deduplicate start across rounds", "APVMPROGRESS 1 start 0 0 running\nAPVMPROGRESS 1 start 9 9 running\n", 1, 2, true},
		{"deduplicate end across status", "APVMPROGRESS 1 end 0 0 error\nAPVMPROGRESS 1 end 9 9 complete\n", 1, 2, true},
		{"line cap", strings.Repeat("x", 161) + good, 0, 1, false},
		{"read cap", strings.Repeat("x", 65536) + good, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := readGuestStartupRecords(strings.NewReader(tc.input))
			require.NoError(t, err)
			require.Equal(t, tc.count, s.ProgressCount)
			require.Equal(t, tc.markers, s.ProgressMarkerCount)
			require.Equal(t, tc.markers-tc.count, s.ProgressNotAcceptedCount)
			require.Equal(t, tc.dropped, s.ProgressDropped)
			require.Zero(t, s.Count)
			require.Zero(t, s.MarkerCount)
			require.Zero(t, s.NotAcceptedCount)
			require.False(t, s.Dropped)
		})
	}
	// 30 old records plus 12 progress records fit simultaneously without loss.
	var b strings.Builder
	b.WriteString("APVMPROGRESS 1 start 0 0 running\n")
	for round := 0; round < 10; round++ {
		for _, unit := range []string{"docker", "import", "guest"} {
			fmt.Fprintf(&b, "APVMUNIT 1 %d %s active running success 0\n", round, unit)
		}
		fmt.Fprintf(&b, "APVMPROGRESS 1 round %d %d running\n", round, round*1000)
	}
	b.WriteString("APVMPROGRESS 1 end 9 9000 complete\n")
	s, err := readGuestStartupRecords(strings.NewReader(b.String()))
	require.NoError(t, err)
	require.Equal(t, 30, s.Count)
	require.Equal(t, 30, s.MarkerCount)
	require.Zero(t, s.NotAcceptedCount)
	require.Equal(t, 12, s.ProgressCount)
	require.Equal(t, 12, s.ProgressMarkerCount)
	require.Zero(t, s.ProgressNotAcceptedCount)
	require.Equal(t, GuestStartupProgressRecord{"end", 9, 9000, "complete"}, s.Progress[11])
	require.False(t, s.Dropped)
	require.False(t, s.ProgressDropped)
	require.Zero(t, s.LastSuccessfulReadUnixNano)
}

// A blocked fetch cannot block or multiply polls, and only a successful fetch
// can replace the coherent payload and host read-completion timestamp.
func TestGuestStartupProgressPollReadCompletion(t *testing.T) {
	var p guestStartupPoll
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	start := time.Now().UnixNano()
	fetch := func() (GuestStartupObservation, error) {
		close(entered)
		<-release
		return GuestStartupObservation{ProgressCount: 1}, nil
	}
	s := p.poll(fetch)
	require.True(t, s.Pending)
	require.Zero(t, s.LastSuccessfulReadUnixNano)
	<-entered
	for i := 0; i < 100; i++ {
		s = p.poll(fetch)
		require.True(t, s.Pending)
		require.Zero(t, s.LastSuccessfulReadUnixNano)
	}
	once.Do(func() { close(release) })
	await := func() GuestStartupObservation {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			p.mu.Lock()
			pending := p.pending
			s := p.last
			p.mu.Unlock()
			if !pending {
				return s
			}
			require.True(t, time.Now().Before(deadline))
			time.Sleep(time.Millisecond)
		}
	}
	s = await()
	require.Equal(t, 1, s.ProgressCount)
	require.GreaterOrEqual(t, s.LastSuccessfulReadUnixNano, start)
	require.LessOrEqual(t, s.LastSuccessfulReadUnixNano, time.Now().UnixNano())
	stamp := s.LastSuccessfulReadUnixNano
	p.poll(func() (GuestStartupObservation, error) {
		return GuestStartupObservation{LastSuccessfulReadUnixNano: 999}, io.ErrClosedPipe
	})
	s = await()
	require.True(t, s.Unavailable)
	require.Equal(t, 1, s.ProgressCount)
	require.Equal(t, stamp, s.LastSuccessfulReadUnixNano)
	// Unchanged and empty successful reads both get a completion time; a caller's
	// timestamp is never accepted as the host clock.
	for _, payload := range []GuestStartupObservation{{ProgressCount: 1}, {}} {
		before := time.Now().UnixNano()
		payload.LastSuccessfulReadUnixNano = 1
		p.poll(func() (GuestStartupObservation, error) { return payload, nil })
		s = await()
		require.GreaterOrEqual(t, s.LastSuccessfulReadUnixNano, before)
		require.Equal(t, payload.ProgressCount, s.ProgressCount)
		require.False(t, s.Unavailable)
	}
}
