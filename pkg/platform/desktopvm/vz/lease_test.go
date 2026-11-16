package vz

import (
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestLocalLeaseDelayedUpdateCannotBuyTime(t *testing.T) {
	now := 20 * time.Second
	l := newLocalLease("boot", 30*time.Second, func() time.Duration { return now })
	require.NoError(t, l.accept(leaseUpdate{Boot: "boot", Deadline: 25 * time.Second, Sequence: 1}))
	now = 26 * time.Second
	require.Error(t, l.accept(leaseUpdate{Boot: "boot", Deadline: 29 * time.Second, Sequence: 2}))
	require.False(t, l.valid())
}
func TestLocalLeaseRejectsWrongBootOrAbsoluteExtension(t *testing.T) {
	for _, u := range []leaseUpdate{{Boot: "other", Deadline: time.Second, Sequence: 1}, {Boot: "boot", Deadline: 21 * time.Second, Sequence: 1}} {
		l := newLocalLease("boot", 20*time.Second, func() time.Duration { return 0 })
		require.Error(t, l.accept(u))
	}
}
