// Package vmguest implements a bounded protocol over one already-bound guest
// connection. It does not dial, provision, or interpret host process identities.
package vmguest

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const MaxFrame = 1 << 20

// MaxBufferedFileSize bounds the host working set of the []byte file API.
// Larger inputs must be staged as separately bounded chunks by the caller.
const MaxBufferedFileSize int64 = 64 << 20

var ErrFileTooLarge = errors.New("guest buffered file limit exceeded")

const version byte = 1

type operation byte

const (
	opExec operation = iota + 1
	opStdin
	opStdinEOF
	opStdout
	opStderr
	opExit
	opPut
	opGet
	opFileSize
	opFileData
	opFileEnd
	opOK
	opHealth
	opCancel
	opInputAck
)

var ErrProtocol = errors.New("guest protocol violation")
var ErrIndeterminate = errors.New("dispatch may already have executed; outcome indeterminate")

// Limits has no unbounded defaults. Root is guest-only trusted configuration;
// it is never sent by the client. All byte and count limits are cumulative.
type Limits struct {
	Root                                        string
	MaxFrame                                    uint32
	MaxInputBytes, MaxOutputBytes, MaxFileBytes int64
	MaxFiles                                    int64
}

func (l Limits) validate() error {
	if l.MaxFrame < 256 || l.MaxFrame > MaxFrame || l.MaxInputBytes <= 0 || l.MaxOutputBytes <= 0 || l.MaxFileBytes <= 0 || l.MaxFiles <= 0 {
		return fmt.Errorf("%w: explicit positive limits required", ErrProtocol)
	}
	return nil
}

// HostGates are bound to one trusted host attempt by the caller. They must
// charge the durable supervisor before returning, honor ctx, and never refund.
// ReserveFile is called once per transfer with its declared exact size; chunks
// are then strictly bounded by that reservation. Even empty files count.
type HostGates struct {
	BeginDispatch func(context.Context, string) (bool, error)
	ReserveOutput func(context.Context, int64) error
	ReserveFile   func(context.Context, int64) error
}

func (g HostGates) validate() error {
	if g.BeginDispatch == nil || g.ReserveOutput == nil || g.ReserveFile == nil {
		return errors.New("all bound host gates are required")
	}
	return nil
}
func readHeader(r io.Reader, max uint32) (operation, uint32, error) {
	var h [6]byte
	if _, e := io.ReadFull(r, h[:]); e != nil {
		return 0, 0, e
	}
	op := operation(h[1])
	n := binary.BigEndian.Uint32(h[2:])
	if h[0] != version || op < opExec || op > opInputAck || n > max {
		return 0, 0, ErrProtocol
	}
	return op, n, nil
}
func writeFrame(w io.Writer, op operation, p []byte, max uint32) error {
	if uint64(len(p)) > uint64(max) {
		return ErrProtocol
	}
	var h [6]byte
	h[0] = version
	h[1] = byte(op)
	binary.BigEndian.PutUint32(h[2:], uint32(len(p)))
	if e := writeAll(w, h[:]); e != nil {
		return e
	}
	return writeAll(w, p)
}
func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, e := w.Write(p)
		if e != nil {
			return e
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
func readPayload(r io.Reader, n uint32) ([]byte, error) {
	p := make([]byte, n)
	_, e := io.ReadFull(r, p)
	return p, e
}
func decode(p []byte, v any) error {
	d := json.NewDecoder(strings.NewReader(string(p)))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return ErrProtocol
	}
	if d.Decode(new(any)) != io.EOF {
		return ErrProtocol
	}
	return nil
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type command struct {
	ID   string
	Argv []string
	Env  map[string]string
}

func (c command) validate() error {
	if !idPattern.MatchString(c.ID) || len(c.Argv) == 0 || len(c.Argv) > 256 || len(c.Env) > 256 {
		return ErrProtocol
	}
	for _, s := range c.Argv {
		if len(s) > 32768 || strings.ContainsRune(s, 0) {
			return ErrProtocol
		}
	}
	if c.Argv[0] == "" {
		return ErrProtocol
	}
	for k, v := range c.Env {
		if !envPattern.MatchString(k) || len(v) > 32768 || strings.ContainsRune(v, 0) {
			return ErrProtocol
		}
	}
	return nil
}
func validPath(p string) error {
	if p == "" || len(p) > 4096 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") {
		return ErrProtocol
	}
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." || len(s) > 255 {
			return ErrProtocol
		}
	}
	return nil
}
