//go:build integration && desktopvm && darwin && arm64 && cgo

package vz

import (
	"bytes"
	"encoding/json"
	"errors"
	apple "github.com/Code-Hex/vz/v3"
	"golang.org/x/sys/unix"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWitnessConsoleNativeConfigurationOnly(t *testing.T) {
	c, err := AcceptanceNewWitnessConsole(time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if c.Device() == nil {
		t.Fatal("missing single serial configuration")
	}
	done := c.Retire()
	if done != c.Retire() {
		t.Fatal("retirement not cached")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retirement not joined")
	}
	if !c.Snapshot().Joined {
		t.Fatal("retirement completion not observed")
	}
}

func witnessConsoleTestLease(t *testing.T, expiry time.Time) *AcceptanceWitnessConsole {
	t.Helper()
	c, err := newAcceptanceWitnessConsole(expiry, func(*os.File, *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error) {
		return nil, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-c.Retire():
		case <-time.After(time.Second):
			t.Error("console retirement did not join")
		}
	})
	return c
}
func witnessConsoleWait(t *testing.T, condition func() bool) {
	t.Helper()
	until := time.Now().Add(time.Second)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("console observation did not complete")
		}
		time.Sleep(time.Millisecond)
	}
}
func TestWitnessConsoleFragmentedWhitelistAndDiscard(t *testing.T) {
	c := witnessConsoleTestLease(t, time.Now().Add(time.Second))
	for _, part := range []string{"APVM", "UNIT 1 0 guest active running success 0\n", "APVMPROGRESS 1 start 0 0 running\n", "APVMUNIT 1 1 secret-token active running success 0\nSECRET\n"} {
		if _, err := c.write.WriteString(part); err != nil {
			t.Fatal(err)
		}
	}
	witnessConsoleWait(t, func() bool { return c.Snapshot().Startup.MarkerCount == 2 })
	s := c.Snapshot()
	if s.Startup.Count != 1 || s.Startup.ProgressCount != 1 || s.Startup.NotAcceptedCount != 1 {
		t.Fatal("whitelist projection missing")
	}
	raw, err := json.Marshal(s)
	if err != nil || bytes.Contains(raw, []byte("SECRET")) || bytes.Contains(raw, []byte("secret-token")) {
		t.Fatal("arbitrary console data escaped")
	}
	drained := make(chan error, 1)
	go func() { _, err := c.write.Write(bytes.Repeat([]byte("x"), 256<<10)); drained <- err }()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("reader stopped at RAM cap")
	}
	witnessConsoleWait(t, func() bool { return c.Snapshot().Capped })
	if c.Snapshot().CapturedBytes != 65536 {
		t.Fatal("capture cap")
	}
	first := c.Retire()
	if first != c.Retire() {
		t.Fatal("retirement not cached")
	}
	<-first
	s = c.Snapshot()
	if !s.Joined || !s.ReaderEnded || !s.EOF || s.Failed {
		t.Fatal("retirement did not actually join")
	}
	if _, err = c.write.WriteString("x"); !errors.Is(err, os.ErrClosed) {
		t.Fatal("write handle still open")
	}
	if _, err = c.input.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatal("input handle still open")
	}
}
func TestWitnessConsoleExpiredForcedCloseAndPartialFailure(t *testing.T) {
	var duplicate *os.File
	c, err := newAcceptanceWitnessConsole(time.Now().Add(-time.Second), func(i, w *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error) {
		fd, e := unix.Dup(int(w.Fd()))
		if e != nil {
			return nil, nil, e
		}
		duplicate = os.NewFile(uintptr(fd), "witness-test-duplicate")
		return nil, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer duplicate.Close()
	start := time.Now()
	<-c.Retire()
	if time.Since(start) > 250*time.Millisecond || !c.Snapshot().Joined || c.Snapshot().EOF {
		t.Fatal("expired retirement failed to force-close pollable reader")
	}
	var input, write *os.File
	c, err = newAcceptanceWitnessConsole(time.Now().Add(time.Hour), func(i, w *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error) {
		input, write = i, w
		return nil, nil, errors.New("secret constructor error")
	})
	if err == nil || c != nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("constructor failure projection")
	}
	if _, e := write.WriteString("x"); !errors.Is(e, os.ErrClosed) {
		t.Fatal("partial write leaked")
	}
	if _, e := input.Read(make([]byte, 1)); !errors.Is(e, os.ErrClosed) {
		t.Fatal("partial input leaked")
	}
}
func TestWitnessConsoleGraceClipsOriginalExpiry(t *testing.T) {
	for _, remaining := range []time.Duration{40 * time.Millisecond, time.Second} {
		var duplicate *os.File
		c, err := newAcceptanceWitnessConsole(time.Now().Add(remaining), func(i, w *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error) {
			fd, e := unix.Dup(int(w.Fd()))
			if e != nil {
				return nil, nil, e
			}
			duplicate = os.NewFile(uintptr(fd), "witness-test-duplicate")
			return nil, nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		done := c.Retire()
		// Scheduling must return before the retained reader/EOF grace completes.
		if time.Since(start) > 100*time.Millisecond {
			t.Fatal("retirement blocked caller")
		}
		<-done
		elapsed := time.Since(start)
		duplicate.Close()
		expected := remaining
		if expected > 500*time.Millisecond {
			expected = 500 * time.Millisecond
		}
		if elapsed < expected/2 || elapsed > expected+250*time.Millisecond || !c.Snapshot().Joined {
			t.Fatal("original expiry clipping or join failed")
		}
	}
}

func TestWitnessConsoleConstructorPanicClosesAndJoins(t *testing.T) {
	var input, write *os.File
	c, err := newAcceptanceWitnessConsole(time.Now().Add(time.Hour), func(i, w *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error) {
		input, write = i, w
		panic("SECRET")
	})
	if c != nil || err != errWitnessConsole {
		t.Fatal("panic did not become fixed constructor failure")
	}
	if _, e := write.WriteString("x"); !errors.Is(e, os.ErrClosed) {
		t.Fatal("panic leaked write")
	}
	if _, e := input.Read(make([]byte, 1)); !errors.Is(e, os.ErrClosed) {
		t.Fatal("panic leaked input")
	}
}
