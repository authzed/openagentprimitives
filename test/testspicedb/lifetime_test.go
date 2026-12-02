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

// Under `go test` the flag is registered and carries the run's own timeout,
// which is what the fixture follows.
func TestTestBinaryTimeout_ReadsTheRunsOwnTimeout(t *testing.T) {
	got := testBinaryTimeout()
	if _, ok := t.Deadline(); !ok {
		assert.Zero(t, got, "a run with no deadline reports no timeout")
		return
	}
	assert.Positive(t, got)
}
