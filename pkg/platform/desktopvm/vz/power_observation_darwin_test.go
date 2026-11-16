//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"net"
	"net/rpc"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type powerTestClock struct{ n atomic.Int64 }

func (c *powerTestClock) Now() executionlease.ClockReading {
	n := c.n.Add(1)
	return executionlease.ClockReading{Wall: time.Unix(1700000000, n), Monotonic: time.Duration(n)}
}
func (*powerTestClock) Tick() <-chan time.Time { return nil }

type powerFailedWorker struct {
	stoppedWorker
	err error
}

func (w powerFailedWorker) Kill() error {
	if w.err != nil {
		return w.err
	}
	return errors.New("unconfirmed test stop")
}
func powerFixture(t *testing.T, w desktopvm.Worker) *powerWatch {
	t.Helper()
	r, b, e := os.Pipe()
	require.NoError(t, e)
	t.Cleanup(func() { closeLogged(b) })
	c := &powerTestClock{}
	s, e := desktopvm.NewSupervisor(desktopvm.WorkerSpec{Parent: r}, w, c)
	require.NoError(t, e)
	t.Cleanup(func() {
		s.Revoke(0)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := s.Await(ctx)
		if _, expectedFailure := w.(powerFailedWorker); expectedFailure {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	})
	return &powerWatch{s: s, now: c.Now}
}

// Drives the same Go stages called by C, without registering OS notifications.
func powerDispatch(w *powerWatch, kind uint32, ackCode int32) error {
	w.received(kind)
	if kind == powerCanSystemSleep {
		w.ackRequested(kind)
		w.ackReturned(kind, ackCode)
		return nil
	}
	err := w.stop(kind)
	if err == nil && kind == powerSystemWillSleep {
		w.ackRequested(kind)
		w.ackReturned(kind, ackCode)
	}
	return err
}
func TestPowerObservationCallbackOrdering(t *testing.T) {
	w := powerFixture(t, stoppedWorker{})
	require.NoError(t, powerDispatch(w, powerCanSystemSleep, 0))
	require.False(t, w.s.ObservePowerEntry().State.Revoked, "permission notification must not stop")
	require.NoError(t, powerDispatch(w, powerSystemWillSleep, -7))
	got := w.snapshot()
	require.False(t, got.Overflow)
	require.Equal(t, uint8(8), got.Count)
	stages := []PowerStage{PowerReceived, PowerACKRequested, PowerACKReturned, PowerReceived, PowerEntryObserved, PowerStopConfirmed, PowerACKRequested, PowerACKReturned}
	for i, stage := range stages {
		require.Equal(t, stage, got.Events[i].Stage)
		require.Equal(t, uint64(i+1), got.Events[i].Sequence)
	}
	require.Equal(t, int32(0), got.Events[2].Outcome)
	require.Equal(t, int32(-7), got.Events[7].Outcome)
	for _, i := range []int{3, 4, 5, 6, 7} {
		require.Equal(t, powerSystemWillSleep, got.Events[i].Kind)
	}
	require.Greater(t, got.Events[4].Entry.At.Monotonic, got.Events[3].At.Monotonic, "witness time differs from receipt")
	stopped := got.Events[5]
	require.Equal(t, desktopvm.Terminated, stopped.Terminal.Phase)
	require.True(t, stopped.Terminal.Revoked)
	require.False(t, stopped.Terminal.TerminatedAt.IsZero())
	require.Equal(t, stopped.At.Monotonic+10*time.Second, stopped.OldAuthorityExpiryUpperBound)
	require.Greater(t, got.Events[6].At.Monotonic, stopped.At.Monotonic)
	require.Greater(t, got.Events[7].At.Monotonic, got.Events[6].At.Monotonic)
}
func TestPowerObservationUnconfirmedStopHasNoAffirmativeACK(t *testing.T) {
	w := powerFixture(t, powerFailedWorker{})
	require.Error(t, powerDispatch(w, powerSystemWillSleep, 0))
	got := w.snapshot()
	require.Equal(t, uint8(3), got.Count)
	require.Equal(t, PowerStopFailed, got.Events[2].Stage)
	require.NotZero(t, got.Events[2].Outcome)
	require.Zero(t, got.Events[2].OldAuthorityExpiryUpperBound)
	for i := 0; i < int(got.Count); i++ {
		require.NotEqual(t, PowerACKRequested, got.Events[i].Stage)
		require.NotEqual(t, PowerACKReturned, got.Events[i].Stage)
	}
}
func TestPowerObservationWakeCannotResume(t *testing.T) {
	w := powerFixture(t, stoppedWorker{})
	require.NoError(t, powerDispatch(w, powerSystemWillSleep, 0))
	require.NoError(t, powerDispatch(w, powerSystemHasPoweredOn, 0))
	got := w.snapshot()
	require.Equal(t, uint8(8), got.Count)
	require.Equal(t, PowerWakeReceived, got.Events[5].Stage)
	require.Equal(t, powerSystemHasPoweredOn, got.Events[5].Kind)
	require.True(t, got.Events[6].Entry.State.Revoked)
	require.False(t, got.Events[6].Entry.AuthorityValid)
	_, e := w.s.Challenge()
	require.Error(t, e)
	require.Error(t, w.s.Start(context.Background(), desktopvm.Resources{}))
	require.Equal(t, desktopvm.Terminated, w.s.ObservePowerEntry().State.Phase)
}
func TestPowerObservationBounds(t *testing.T) {
	w := powerFixture(t, stoppedWorker{})
	for i := 0; i < 16; i++ {
		w.received(powerCanSystemSleep)
	}
	got := w.snapshot()
	require.Equal(t, uint8(16), got.Count)
	require.False(t, got.Overflow)
	w.received(powerSystemWillSleep)
	after := w.snapshot()
	require.True(t, after.Overflow)
	require.Equal(t, uint8(16), after.Count)
	require.Equal(t, got.Events, after.Events, "overflow must preserve original history")
	after.Events[0].Outcome = 99
	require.Zero(t, w.snapshot().Events[0].Outcome, "snapshot must be independent copy")
	// A reader racing receipt still receives bounded self-consistent copies.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			w.received(powerSystemHasPoweredOn)
		}
	}()
	for i := 0; i < 100; i++ {
		require.Equal(t, uint8(16), w.snapshot().Count)
	}
	<-done
	// A failed worker can produce arbitrary diagnostics; only bounded fields cross RPC.
	sensitive := strings.Repeat("synthetic-sensitive-marker", 10000)
	failed := powerFixture(t, powerFailedWorker{err: errors.New(sensitive)})
	require.Error(t, powerDispatch(failed, powerSystemWillSleep, 0))
	require.Error(t, powerDispatch(failed, powerSystemHasPoweredOn, 0))
	conn, peer := net.Pipe()
	client := rpc.NewClient(conn)
	defer closeLogged(client)
	defer closeLogged(peer)
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("Supervisor", &supervisorRPC{power: failed}))
	go server.ServeConn(peer)
	var observed PowerObservation
	require.NoError(t, client.Call("Supervisor.PowerSnapshot", Empty{}, &observed))
	for i := 0; i < int(observed.Count); i++ {
		require.True(t, observed.Events[i].Entry.State.Error == "", "entry retains free-text diagnostic")
		require.True(t, observed.Events[i].Terminal.Error == "", "terminal retains free-text diagnostic")
	}
	encoded, e := json.Marshal(observed)
	require.NoError(t, e)
	require.NotContains(t, string(encoded), "synthetic-sensitive-marker")
	require.Less(t, len(encoded), 24000)
	var out PowerObservation
	require.Error(t, (&supervisorRPC{}).PowerSnapshot(Empty{}, &out), "absent watch is uncertainty")
}

type powerSnapshotService struct{ entered, release chan struct{} }

func (s *powerSnapshotService) PowerSnapshot(Empty, *PowerObservation) error {
	if s.entered != nil {
		close(s.entered)
		<-s.release
	}
	return nil
}
func (*powerSnapshotService) Ping(Empty, *Empty) error { return nil }

type joiningPowerConn struct {
	net.Conn
	entered, release chan struct{}
	completed        atomic.Bool
}

func (c *joiningPowerConn) Close() error {
	err := c.Conn.Close()
	close(c.entered)
	<-c.release
	c.completed.Store(true)
	return err
}
func TestPowerObservationSnapshotBoundsSubmissionAndReply(t *testing.T) {
	t.Run("blocked submission", func(t *testing.T) {
		conn, peer := net.Pipe()
		client := rpc.NewClient(conn)
		defer closeLogged(client)
		defer closeLogged(peer)
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { _, e := (&proxy{client: client}).powerSnapshot(ctx); done <- e }()
		select {
		case e := <-done:
			require.Error(t, e)
		case <-time.After(time.Second):
			t.Fatal("blocked submission exceeded parent deadline")
		}
	})
	t.Run("default three second cap", func(t *testing.T) {
		conn, peer := net.Pipe()
		client := rpc.NewClient(conn)
		defer closeLogged(client)
		defer closeLogged(peer)
		done := make(chan error, 1)
		go func() { _, e := (&proxy{client: client}).powerSnapshot(context.Background()); done <- e }()
		select {
		case e := <-done:
			require.Error(t, e)
		case <-time.After(4 * time.Second):
			t.Fatal("snapshot exceeded its own three second cap")
		}
	})
	t.Run("blocked reply", func(t *testing.T) {
		conn, peer := net.Pipe()
		client := rpc.NewClient(conn)
		defer closeLogged(client)
		defer closeLogged(peer)
		svc := &powerSnapshotService{entered: make(chan struct{}), release: make(chan struct{})}
		defer close(svc.release)
		server := rpc.NewServer()
		require.NoError(t, server.RegisterName("Supervisor", svc))
		go server.ServeConn(peer)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, e := (&proxy{client: client}).powerSnapshot(ctx); done <- e }()
		select {
		case <-svc.entered:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("snapshot never submitted")
		}
		cancel()
		select {
		case e := <-done:
			require.Error(t, e)
		case <-time.After(time.Second):
			t.Fatal("blocked reply exceeded cancellation")
		}
	})
	t.Run("expired parent", func(t *testing.T) {
		conn, peer := net.Pipe()
		client := rpc.NewClient(conn)
		defer closeLogged(client)
		defer closeLogged(peer)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, e := (&proxy{client: client}).powerSnapshot(ctx)
		require.ErrorIs(t, e, context.Canceled)
		require.Equal(t, PowerObservation{}, got)
	})
	t.Run("success disarms watchdog", func(t *testing.T) {
		conn, peer := net.Pipe()
		client := rpc.NewClient(conn)
		defer closeLogged(client)
		defer closeLogged(peer)
		server := rpc.NewServer()
		require.NoError(t, server.RegisterName("Supervisor", &powerSnapshotService{}))
		go server.ServeConn(peer)
		ctx, cancel := context.WithCancel(context.Background())
		_, e := (&proxy{client: client}).powerSnapshot(ctx)
		require.NoError(t, e)
		cancel()
		require.NoError(t, client.Call("Supervisor.Ping", Empty{}, &Empty{}))
	})
	t.Run("deadline watchdog positively joins", func(t *testing.T) {
		conn, peer := net.Pipe()
		defer closeLogged(peer)
		joined := &joiningPowerConn{Conn: conn, entered: make(chan struct{}), release: make(chan struct{})}
		var once sync.Once
		releaseClose := func() { once.Do(func() { close(joined.release) }) }
		defer releaseClose()
		client := rpc.NewClient(joined)
		defer closeLogged(client)
		svc := &powerSnapshotService{entered: make(chan struct{}), release: make(chan struct{})}
		defer close(svc.release)
		server := rpc.NewServer()
		require.NoError(t, server.RegisterName("Supervisor", svc))
		go server.ServeConn(peer)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan bool, 1)
		go func() {
			_, e := (&proxy{client: client}).powerSnapshot(ctx)
			done <- (e != nil && joined.completed.Load())
		}()
		select {
		case <-svc.entered:
		case <-time.After(time.Second):
			releaseClose()
			t.Fatal("snapshot never submitted")
		}
		cancel()
		select {
		case <-joined.entered:
		case <-time.After(time.Second):
			releaseClose()
			t.Fatal("private client was not closed")
		}
		select {
		case <-done:
			t.Fatal("snapshot returned before watchdog close completed")
		default:
		}
		releaseClose()
		select {
		case completed := <-done:
			require.True(t, completed)
		case <-time.After(time.Second):
			t.Fatal("snapshot did not join completed watchdog")
		}
	})
}
