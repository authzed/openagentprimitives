//go:build integration && desktopvm && darwin && arm64 && cgo

package vz

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"time"

	apple "github.com/Code-Hex/vz/v3"
)

// AcceptanceWitnessConsole owns one serial port and its RAM-only reader. No
// console bytes, reader, descriptor or arbitrary-data API leaves this lease.
// Retain it until Retire completes, after native stop and physical absence.
type AcceptanceWitnessConsole struct {
	input, read, write  *os.File
	attachment          *apple.FileHandleSerialPortAttachment
	device              *apple.VirtioConsoleDeviceSerialPortConfiguration
	expiry              time.Time
	mu                  sync.Mutex
	capture             []byte
	capped, eof, failed bool
	readerDone          chan struct{}
	retireOnce          sync.Once
	retired             chan struct{}
}
type AcceptanceWitnessConsoleSnapshot struct {
	Startup       GuestStartupObservation `json:"startup"`
	CapturedBytes int                     `json:"captured_bytes"`
	Capped        bool                    `json:"capped"`
	EOF           bool                    `json:"eof"`
	ReaderEnded   bool                    `json:"reader_ended"`
	Joined        bool                    `json:"joined"`
	Failed        bool                    `json:"failed"`
}

var errWitnessConsole = errors.New("witness console unavailable")

type witnessConsoleBuilder func(*os.File, *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error)

func AcceptanceNewWitnessConsole(originalExpiry time.Time) (*AcceptanceWitnessConsole, error) {
	return newAcceptanceWitnessConsole(originalExpiry, func(input, write *os.File) (*apple.FileHandleSerialPortAttachment, *apple.VirtioConsoleDeviceSerialPortConfiguration, error) {
		attachment, err := apple.NewFileHandleSerialPortAttachment(input, write)
		if err != nil {
			return attachment, nil, err
		}
		device, err := apple.NewVirtioConsoleDeviceSerialPortConfiguration(attachment)
		return attachment, device, err
	})
}
func newAcceptanceWitnessConsole(expiry time.Time, build witnessConsoleBuilder) (c *AcceptanceWitnessConsole, err error) {
	c = &AcceptanceWitnessConsole{expiry: expiry, readerDone: make(chan struct{}), retired: make(chan struct{}), capture: make([]byte, 0, 65536)}
	started := false
	defer func() {
		if recover() != nil {
			err = errWitnessConsole
		}
		if err != nil {
			// A failed constructor has no native VM. Close immediately and join every
			// partial resource before returning the fixed error to its caller.
			c.expiry = time.Time{}
			if !started {
				close(c.readerDone)
			}
			<-c.Retire()
			c = nil
			err = errWitnessConsole
		}
	}()
	c.read, c.write, err = os.Pipe()
	if err != nil {
		return c, err
	}
	c.input, err = os.Open(os.DevNull)
	if err != nil {
		return c, err
	}
	go c.drain()
	started = true
	// Code-Hex calls Fd only on these two ends, and retains no Go files. Never
	// call Fd on read: it must remain pollable so Close can unblock Read.
	c.attachment, c.device, err = build(c.input, c.write)
	return c, err
}
func (c *AcceptanceWitnessConsole) Device() *apple.VirtioConsoleDeviceSerialPortConfiguration {
	return c.device
}
func (c *AcceptanceWitnessConsole) drain() {
	defer func() {
		if recover() != nil {
			c.mu.Lock()
			c.failed = true
			c.mu.Unlock()
		}
		close(c.readerDone)
	}()
	var buf [4096]byte
	for {
		n, err := c.read.Read(buf[:])
		c.mu.Lock()
		remaining := 65536 - len(c.capture)
		take := n
		if take > remaining {
			take = remaining
			c.capped = true
		}
		c.capture = append(c.capture, buf[:take]...)
		if errors.Is(err, io.EOF) {
			c.eof = true
		} else if err != nil && !errors.Is(err, os.ErrClosed) {
			c.failed = true
		}
		c.mu.Unlock()
		if err != nil {
			return
		}
	}
}
func (c *AcceptanceWitnessConsole) Snapshot() AcceptanceWitnessConsoleSnapshot {
	c.mu.Lock()
	data := append([]byte(nil), c.capture...)
	s := AcceptanceWitnessConsoleSnapshot{CapturedBytes: len(data), Capped: c.capped, EOF: c.eof, Failed: c.failed}
	c.mu.Unlock()
	// Whitelist parsing is bounded memory work, outside the capture mutex.
	var err error
	s.Startup, err = readGuestStartupRecords(bytes.NewReader(data))
	if err != nil {
		s.Startup.Unavailable = true
		s.Failed = true
	}
	select {
	case <-c.readerDone:
		s.ReaderEnded = true
	default:
	}
	select {
	case <-c.retired:
		s.Joined = true
	default:
	}
	return s
}
func (c *AcceptanceWitnessConsole) closeFile(f *os.File) {
	if f != nil {
		if err := f.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			c.mu.Lock()
			c.failed = true
			c.mu.Unlock()
		}
	}
}

// Retire only schedules work. Its cached channel closes after actual file
// closure and reader completion. It never waits on the caller/stop owner.
func (c *AcceptanceWitnessConsole) Retire() <-chan struct{} {
	c.retireOnce.Do(func() {
		go func() {
			defer func() {
				if recover() != nil {
					c.mu.Lock()
					c.failed = true
					c.mu.Unlock()
				}
				c.closeFile(c.write)
				c.closeFile(c.input)
				c.closeFile(c.read)
				<-c.readerDone
				runtime.KeepAlive(c.attachment)
				runtime.KeepAlive(c.device)
				close(c.retired)
			}()
			c.closeFile(c.write)
			c.closeFile(c.input)
			grace := time.Until(c.expiry)
			if grace > 500*time.Millisecond {
				grace = 500 * time.Millisecond
			}
			if grace > 0 {
				timer := time.NewTimer(grace)
				select {
				case <-c.readerDone:
				case <-timer.C:
				}
				timer.Stop()
			}
		}()
	})
	return c.retired
}
