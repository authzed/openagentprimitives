package executionlease

import (
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

// Catches clock/high-water mutation, inclusive expiry, and sampling outside mu.
func TestAuthorityObservationReadOnlyAndClockPoint(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		sample, high, deadline, absolute time.Duration
		revoked, valid                   bool
	}{
		{"valid", 3, 2, 5, 10, false, true},
		{"backward locally floored", 1, 4, 5, 10, false, true},
		{"floor expired", 1, 5, 5, 10, false, false},
		{"zero deadline", 0, 0, 0, 10, false, false},
		{"deadline equality", 5, 2, 5, 10, false, false},
		{"absolute equality", 5, 2, 9, 5, false, false},
		{"revoked", 3, 2, 5, 10, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &Verifier{highWater: tc.high, deadline: tc.deadline, absoluteMonotonic: tc.absolute, revoked: tc.revoked, challenge: "outstanding", started: 1, generation: 7, sequence: 9}
			wall := time.Unix(1700000000, 0)
			sampled := false
			v.now = func() ClockReading {
				sampled = true
				if v.mu.TryLock() {
					v.mu.Unlock()
					t.Error("clock sampled outside verifier lock")
				}
				return ClockReading{Wall: wall, Monotonic: tc.sample}
			}
			got := v.ObserveAuthority()
			require.True(t, sampled)
			require.Equal(t, tc.valid, got.Valid)
			require.Equal(t, wall, got.At.Wall)
			want := tc.sample
			if tc.high > want {
				want = tc.high
			}
			require.Equal(t, want, got.At.Monotonic)
			require.Equal(t, tc.high, v.highWater)
			require.Equal(t, tc.deadline, v.deadline)
			require.Equal(t, tc.absolute, v.absoluteMonotonic)
			require.Equal(t, tc.revoked, v.revoked)
			require.Equal(t, "outstanding", v.challenge)
			require.Equal(t, time.Duration(1), v.started)
			require.Equal(t, uint64(7), v.generation)
			require.Equal(t, uint64(9), v.sequence)
		})
	}
}
