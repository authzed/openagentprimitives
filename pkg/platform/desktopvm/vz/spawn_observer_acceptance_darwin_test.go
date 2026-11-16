//go:build darwin && arm64 && cgo && desktopvm

package vz

import (
	"github.com/stretchr/testify/require"
	"os/exec"
	"testing"
	"time"
)

func TestSupervisorSpawnObservationPrecedesWait(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "captured", true: "unknown birth"}[failed], func(t *testing.T) {
			observed, release, waitStarted, returned := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			previous := supervisorSpawnObserver
			defer func() { supervisorSpawnObserver = previous }()
			var observationFailed bool
			supervisorSpawnObserver = func(*exec.Cmd, launch) { close(observed); <-release; observationFailed = failed }
			go func() { startSupervisorWait(nil, launch{}, func() { close(waitStarted) }); close(returned) }()
			<-observed
			select {
			case <-waitStarted:
				t.Error("waiting/reaping began before birth observation finished")
			default:
			}
			close(release)
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("observation did not unwind")
			}
			require.Equal(t, failed, observationFailed)
			select {
			case <-waitStarted:
			default:
				t.Fatal("wait must start even when birth observation fails")
			}
		})
	}
}
