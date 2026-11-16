//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
)

type stoppedWorker struct{}

func (stoppedWorker) Configure(desktopvm.Resources) error { return nil }
func (stoppedWorker) Start(context.Context) error         { return nil }
func (stoppedWorker) Stop(context.Context) error          { return nil }
func (stoppedWorker) Kill() error                         { return nil }
func (stoppedWorker) Wait() error                         { return nil }
func TestSleepNotificationLatchesTerminationAndNeverResumes(t *testing.T) {
	read, write, e := os.Pipe()
	require.NoError(t, e)
	defer closeLogged(write)
	c, e := newHostClock()
	require.NoError(t, e)
	s, e := desktopvm.NewSupervisor(desktopvm.WorkerSpec{Parent: read}, stoppedWorker{}, c)
	require.NoError(t, e)
	require.NoError(t, stopForPower(s))
	require.True(t, s.Snapshot().Revoked)
	require.Equal(t, desktopvm.Terminated, s.Snapshot().Phase)
	_, e = s.Challenge()
	require.Error(t, e)
	require.NoError(t, stopForPower(s))
}
