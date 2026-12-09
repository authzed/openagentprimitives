//go:build integration || e2e

package testspicedb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// The container must outlive every test that can still be running: a lifetime
// at or under the binary's own timeout stops SpiceDB under a test that had
// time left.
func TestContainerLifetime(t *testing.T) {
	cases := []struct {
		name        string
		testTimeout time.Duration
		want        time.Duration
	}{
		{name: "no timeout: the long default", testTimeout: 0, want: untimedContainerLifetime},
		{name: "default 10m timeout: the floor", testTimeout: 10 * time.Minute, want: minContainerLifetime},
		{name: "timeout just under the floor: timeout plus margin", testTimeout: 19 * time.Minute, want: 21 * time.Minute},
		{name: "e2e package timeout: timeout plus margin", testTimeout: 40 * time.Minute, want: 42 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := containerLifetime(tc.testTimeout)
			assert.Equal(t, tc.want, got)
			if tc.testTimeout > 0 {
				assert.Greater(t, got, tc.testTimeout, "the container must outlive the binary's deadline")
			}
		})
	}
}

// binaryStart is taken during package initialization, moments before
// testing.M.Run starts the alarm that t.Deadline is measured from (this
// package's TestMain calls m.Run first thing).
var binaryStart = time.Now()

// Under `go test` the flag is registered and carries the run's own timeout,
// which is what the fixture follows. t.Deadline is the binary's start plus that
// same timeout, so the value read minus the time left until the deadline is how
// long the binary has been running. A value unrelated to the real flag (a
// hardcoded constant) misses that by however far it is off.
func TestTestBinaryTimeout_ReadsTheRunsOwnTimeout(t *testing.T) {
	got := testBinaryTimeout()
	deadline, ok := t.Deadline()
	if !ok {
		assert.Zero(t, got, "a run with no deadline reports no timeout")
		return
	}
	elapsed := got - time.Until(deadline)
	assert.InDelta(t, time.Since(binaryStart), elapsed, float64(5*time.Second),
		"the timeout read must be the run's own -test.timeout, not some other duration")
}
