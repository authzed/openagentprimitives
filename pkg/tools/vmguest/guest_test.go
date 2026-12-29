package vmguest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func testLimits(root string) Limits {
	root, _ = filepath.EvalSymlinks(root)
	return Limits{Root: root, MaxFrame: 4096, MaxInputBytes: 8192, MaxOutputBytes: 8192, MaxFileBytes: 8192, MaxFiles: 8}
}
func testGates() HostGates {
	return HostGates{BeginDispatch: func(context.Context, string) (bool, error) { return true, nil }, ReserveOutput: func(context.Context, int64) error { return nil }, ReserveFile: func(context.Context, int64) error { return nil }}
}
func testClient(t *testing.T, l Limits, g HostGates) *Client {
	t.Helper()
	a, b := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, b, l) }()
	c, err := NewClient(a, "dispatch-1", l, g)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		_ = c.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("guest did not stop")
		}
	})
	return c
}

// Removing anchored no-follow opens would allow either link case to escape.
func TestGuestFileBoundary(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	require.NoError(t, os.Symlink(root, filepath.Join(root, "inside")))
	var c *Client
	for _, p := range []string{"../escape", "/absolute", "a/../escape", "link/escape", "inside/escape"} {
		c = testClient(t, testLimits(root), testGates())
		require.Error(t, c.PutFile(context.Background(), p, []byte("bad")), p)
	}
	// A rejected operation closes the protocol; use a fresh connection for success.
	c = testClient(t, testLimits(root), testGates())
	require.NoError(t, c.PutFile(context.Background(), "a/b.txt", []byte("hello")))
	got, err := c.GetFile(context.Background(), "a/b.txt")
	require.NoError(t, err)
	require.Equal(t, []byte("hello"), got)
	for p, mode := range map[string]os.FileMode{"a": 0755, "a/b.txt": 0644} {
		st, e := os.Stat(filepath.Join(root, p))
		require.NoError(t, e)
		require.Equal(t, mode, st.Mode().Perm())
	}
}

// A denied reservation must return promptly even while consumers ignore output.
func TestGuestOutputLimit(t *testing.T) {
	g := testGates()
	g.ReserveOutput = func(context.Context, int64) error { return errors.New("host exhausted") }
	c := testClient(t, testLimits(t.TempDir()), g)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, e := c.StreamExec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "while :; do printf 1234567890; done"}, Stdin: bytes.NewReader(nil)})
	require.NoError(t, e)
	_, e = s.Wait()
	require.Error(t, e)
	require.NoError(t, s.Close())
}

// A completed dispatch and an ambiguous prior durable intent must never rerun.
func TestGuestDuplicateDispatch(t *testing.T) {
	root := t.TempDir()
	c := testClient(t, testLimits(root), testGates())
	req := toolsexec.Request{Command: []string{"/bin/sh", "-c", "printf x >> counter; printf done"}}
	r, e := c.Exec(context.Background(), req)
	require.NoError(t, e)
	require.Equal(t, "done", string(r.Stdout))
	r, e = c.Exec(context.Background(), req)
	require.NoError(t, e)
	require.Equal(t, "done", string(r.Stdout))
	b, e := os.ReadFile(filepath.Join(root, "counter"))
	require.NoError(t, e)
	require.Equal(t, "x", string(b))
	g := testGates()
	g.BeginDispatch = func(context.Context, string) (bool, error) { return false, nil }
	c = testClient(t, testLimits(root), g)
	_, e = c.Exec(context.Background(), req)
	require.ErrorIs(t, e, ErrIndeterminate)
	b, e = os.ReadFile(filepath.Join(root, "counter"))
	require.NoError(t, e)
	require.Equal(t, "x", string(b))
}

func TestGuestProtocolRejectsUnknownOperation(t *testing.T) {
	for _, h := range [][]byte{{1, 255, 0, 0, 0, 0}, {1, 1, 127, 255, 255, 255}, {2, 1, 0, 0, 0, 0}} {
		a, b := net.Pipe()
		done := make(chan error, 1)
		go func() { done <- Serve(context.Background(), b, testLimits(t.TempDir())) }()
		_, e := a.Write(h)
		require.NoError(t, e)
		select {
		case e := <-done:
			require.Error(t, e)
		case <-time.After(time.Second):
			t.Fatal("bad header blocked")
		}
		_ = a.Close()
	}
}

func TestGuestTransferBudgets(t *testing.T) {
	for _, kind := range []string{"bytes", "count", "host"} {
		t.Run(kind, func(t *testing.T) {
			l := testLimits(t.TempDir())
			g := testGates()
			switch kind {
			case "bytes":
				l.MaxFileBytes = 3
			case "count":
				l.MaxFiles = 1
			case "host":
				g.ReserveFile = func(context.Context, int64) error { return errors.New("host file limit") }
			}
			c := testClient(t, l, g)
			if kind == "count" {
				require.NoError(t, c.PutFile(context.Background(), "one", nil))
			}
			require.Error(t, c.PutFile(context.Background(), "two", []byte("four")))
		})
	}
}

func TestGuestCancellationUnblocksOutputAndStdin(t *testing.T) {
	c := testClient(t, testLimits(t.TempDir()), testGates())
	ctx, cancel := context.WithCancel(context.Background())
	s, e := c.StreamExec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "while :; do printf flood; done"}})
	require.NoError(t, e)
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = s.Stdin.Write(make([]byte, 16000)) })
	cancel()
	done := make(chan struct{})
	go func() { _, _ = s.Wait(); wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancellation blocked behind data")
	}
	_ = s.Close()
}

func TestGuestGetRejectsOversendBeforeAllocation(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	g := testGates()
	var charged int64
	g.ReserveFile = func(_ context.Context, n int64) error { charged += n; return nil }
	c, e := NewClient(a, "dispatch-1", testLimits(t.TempDir()), g)
	require.NoError(t, e)
	defer c.Close()
	go func() {
		var h [6]byte
		_, _ = io.ReadFull(b, h[:])
		p := make([]byte, binary.BigEndian.Uint32(h[2:]))
		_, _ = io.ReadFull(b, p)
		_ = writeFrame(b, opFileSize, []byte{0, 0, 0, 0, 0, 0, 0, 1}, 4096)
		_, _ = b.Write([]byte{1, byte(opFileData), 0, 0, 0, 2}) // no body: reject without waiting for allocation/read
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, e = c.GetFile(ctx, "a")
	require.Error(t, e)
	require.Equal(t, int64(1), charged)
}

func FuzzFrameHeader(f *testing.F) {
	f.Add([]byte{1, 1, 0, 0, 0, 0})
	f.Add([]byte{1, 255, 255, 255, 255, 255})
	f.Fuzz(func(t *testing.T, b []byte) {
		op, n, e := readHeader(bytes.NewReader(b), 4096)
		if e == nil {
			require.GreaterOrEqual(t, len(b), 6)
			require.Equal(t, byte(1), b[0])
			require.GreaterOrEqual(t, int(op), 1)
			require.LessOrEqual(t, int(op), 15)
			require.LessOrEqual(t, n, uint32(4096))
		}
	})
}
func FuzzGuestPath(f *testing.F) {
	f.Add("a/b.txt")
	f.Add("../escape")
	f.Fuzz(func(t *testing.T, p string) {
		if validPath(p) == nil {
			require.NotEmpty(t, p)
			require.Equal(t, p, path.Clean(p))
			require.False(t, path.IsAbs(p))
			require.NotContains(t, p, "\x00")
			require.NotContains(t, p, "\\")
			for _, component := range strings.Split(p, "/") {
				require.NotEqual(t, "..", component)
				require.NotEqual(t, ".", component)
				require.LessOrEqual(t, len(component), 255)
			}
		}
	})
}

// Normal completion retires stdin/cancellation before releasing the connection.
func TestGuestHarvestAfterExecution(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "exec", true: "stream"}[streaming], func(t *testing.T) {
			c := testClient(t, testLimits(t.TempDir()), testGates())
			require.NoError(t, c.PutFile(context.Background(), "input", []byte("source")))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := toolsexec.Request{Command: []string{"/bin/sh", "-c", "cat input > output; printf ok"}, Stdin: bytes.NewReader(nil)}
			if streaming {
				s, e := c.StreamExec(ctx, req)
				require.NoError(t, e)
				b, e := io.ReadAll(s.Stdout)
				require.NoError(t, e)
				require.Equal(t, "ok", string(b))
				_, e = s.Wait()
				require.NoError(t, e)
				require.NoError(t, s.Close())
			} else {
				r, e := c.Exec(ctx, req)
				require.NoError(t, e)
				require.Equal(t, "ok", string(r.Stdout))
			}
			cancel() // Must not close a connection now owned by the harvest operation.
			b, e := c.GetFile(context.Background(), "output")
			require.NoError(t, e)
			require.Equal(t, "source", string(b))
			require.NoError(t, c.Health(context.Background()))
		})
	}
}

func TestGuestSpecialFileRejected(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, unix.Mkfifo(filepath.Join(root, "fifo"), 0600))
	for _, put := range []bool{false, true} {
		t.Run(map[bool]string{false: "get", true: "put"}[put], func(t *testing.T) {
			c := testClient(t, testLimits(root), testGates())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if put {
				require.Error(t, c.PutFile(ctx, "fifo", nil))
			} else {
				_, e := c.GetFile(ctx, "fifo")
				require.Error(t, e)
			}
		})
	}
}

// Local and durable gates must account for combined stdout/stderr, including
// frames which would exceed capture limits. A denied payload is never read.
func TestGuestOutputReservationPrecedesPayload(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	g := testGates()
	g.ReserveOutput = func(context.Context, int64) error { return errors.New("exhausted") }
	c, e := NewClient(a, "stable-id", testLimits(t.TempDir()), g)
	require.NoError(t, e)
	defer c.Close()
	go func() {
		op, n, e := readHeader(b, 4096)
		if e != nil || op != opExec {
			return
		}
		_, _ = readPayload(b, n)
		_, _ = b.Write([]byte{1, byte(opStdout), 0, 0, 0, 10})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, e := c.StreamExec(ctx, toolsexec.Request{Command: []string{"fixture"}})
	require.NoError(t, e)
	_, e = s.Wait()
	require.ErrorContains(t, e, "exhausted")
	_ = s.Close()
}

func TestGuestParentsIgnoreRestrictiveUmask(t *testing.T) {
	// Umask is process-global, so this test must not run in parallel.
	old := unix.Umask(0077)
	defer unix.Umask(old)
	root := t.TempDir()
	c := testClient(t, testLimits(root), testGates())
	require.NoError(t, c.PutFile(context.Background(), "parent/file", nil))
	st, e := os.Stat(filepath.Join(root, "parent"))
	require.NoError(t, e)
	require.Equal(t, os.FileMode(0755), st.Mode().Perm())
}

type brokenInput struct{}

func (brokenInput) Read([]byte) (int, error) { return 0, errors.New("source input failed") }
func TestGuestFiniteStdinFailureIsReported(t *testing.T) {
	c := testClient(t, testLimits(t.TempDir()), testGates())
	_, e := c.Exec(context.Background(), toolsexec.Request{Command: []string{"/bin/cat"}, Stdin: brokenInput{}})
	require.ErrorContains(t, e, "source input failed")
}
func TestGuestFiniteStdinWriterIsClosed(t *testing.T) {
	c := testClient(t, testLimits(t.TempDir()), testGates())
	s, e := c.StreamExec(context.Background(), toolsexec.Request{Command: []string{"/bin/cat"}, Stdin: bytes.NewReader(nil)})
	require.NoError(t, e)
	_, e = s.Stdin.Write([]byte("unexpected"))
	require.Error(t, e)
	_, _ = io.Copy(io.Discard, s.Stdout)
	_, e = s.Wait()
	require.NoError(t, e)
	_ = s.Close()
}

func TestGuestCommandCountsAgainstInputLimit(t *testing.T) {
	l := testLimits(t.TempDir())
	l.MaxInputBytes = 8
	c := testClient(t, l, testGates())
	_, e := c.Exec(context.Background(), toolsexec.Request{Command: []string{"/bin/true"}})
	require.Error(t, e)
}

func TestGuestStdinBackpressure(t *testing.T) {
	root := t.TempDir()
	flood := bytes.Repeat([]byte("o"), 262144)
	require.NoError(t, os.WriteFile(filepath.Join(root, "flood"), flood, 0644))
	l := testLimits(root)
	l.MaxInputBytes = 1048576
	l.MaxOutputBytes = 1048576
	c := testClient(t, l, testGates())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, e := c.StreamExec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "printf ready; cat flood; cat"}})
	require.NoError(t, e)
	defer s.Close()
	var ready [5]byte
	_, e = io.ReadFull(s.Stdout, ready[:])
	require.NoError(t, e)
	require.Equal(t, "ready", string(ready[:]))
	written := make(chan error, 1)
	go func() {
		_, e := s.Stdin.Write(bytes.Repeat([]byte("i"), 262144))
		if e == nil {
			e = s.Stdin.Close()
		}
		written <- e
	}()
	select {
	case e := <-written:
		require.NoError(t, e)
		t.Fatal("stdin should backpressure while output is not consumed")
	case <-time.After(50 * time.Millisecond):
	}
	b, e := io.ReadAll(s.Stdout)
	require.NoError(t, e)
	require.Len(t, b, 524288)
	require.NoError(t, <-written)
	_, e = s.Wait()
	require.NoError(t, e)
}

func TestGuestTruncatedOutputStillCharged(t *testing.T) {
	root := t.TempDir()
	data := bytes.Repeat([]byte("x"), toolsexec.MaxStreamBytes+17)
	require.NoError(t, os.WriteFile(filepath.Join(root, "fixture"), data, 0644))
	l := testLimits(root)
	l.MaxOutputBytes = 2 << 20
	g := testGates()
	var charged int64
	g.ReserveOutput = func(_ context.Context, n int64) error { charged += n; return nil }
	c := testClient(t, l, g)
	r, e := c.Exec(context.Background(), toolsexec.Request{Command: []string{"/bin/cat", "fixture"}})
	require.NoError(t, e)
	require.Len(t, r.Stdout, 1048576)
	require.True(t, r.StdoutTruncated)
	require.Equal(t, int64(1048593), charged)
}
func TestGuestFileCountIncludesBothDirections(t *testing.T) {
	l := testLimits(t.TempDir())
	l.MaxFiles = 1
	c := testClient(t, l, testGates())
	require.NoError(t, c.PutFile(context.Background(), "file", nil))
	_, e := c.GetFile(context.Background(), "file")
	require.Error(t, e)
}
func TestGuestRejectsMalformedCommand(t *testing.T) {
	for _, body := range []string{`{"ID":"bad/id","Argv":["fixture"]}`, `{"ID":"good","Argv":[]}`, `{"ID":"good","Argv":["fixture"],"Env":{"BAD=NAME":"value"}}`, `{"ID":"good","Argv":["fixture"],"URL":"forbidden"}`} {
		a, b := net.Pipe()
		l := testLimits(t.TempDir())
		done := make(chan error, 1)
		go func() { done <- Serve(context.Background(), b, l) }()
		require.NoError(t, writeFrame(a, opExec, []byte(body), 4096))
		select {
		case e := <-done:
			require.Error(t, e)
		case <-time.After(time.Second):
			t.Fatal("malformed command blocked")
		}
		_ = a.Close()
	}
}

func TestGuestHostRejectsWrongState(t *testing.T) {
	for _, h := range [][]byte{{1, byte(opFileData), 0, 0, 0, 1}, {1, byte(opInputAck), 0, 0, 0, 0}, {1, 255, 0, 0, 0, 0}, {1, byte(opStdout), 127, 255, 255, 255}} {
		a, b := net.Pipe()
		c, e := NewClient(a, "stable", testLimits(t.TempDir()), testGates())
		require.NoError(t, e)
		go func() {
			defer b.Close()
			_, n, e := readHeader(b, 4096)
			if e != nil {
				return
			}
			_, _ = readPayload(b, n)
			_, _ = b.Write(h)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		s, e := c.StreamExec(ctx, toolsexec.Request{Command: []string{"fixture"}})
		require.NoError(t, e)
		_, e = s.Wait()
		require.Error(t, e)
		_ = s.Close()
		_ = c.Close()
		cancel()
	}
}

func TestGuestInvalidStatusIsNotSuccessfulOutcome(t *testing.T) {
	for _, status := range []string{"null", "-1"} {
		t.Run(status, func(t *testing.T) {
			a, b := net.Pipe()
			c, e := NewClient(a, "stable", testLimits(t.TempDir()), testGates())
			require.NoError(t, e)
			defer c.Close()
			go func() {
				defer b.Close()
				_, n, e := readHeader(b, 4096)
				if e != nil {
					return
				}
				_, _ = readPayload(b, n)
				_ = writeFrame(b, opExit, []byte(status), 4096)
			}()
			s, e := c.StreamExec(context.Background(), toolsexec.Request{Command: []string{"fixture"}})
			require.NoError(t, e)
			r, e := s.Wait()
			require.Error(t, e)
			require.Equal(t, int32(-1), r.ExitCode)
			_ = s.Close()
		})
	}
}

type delayedOversizedInput struct {
	release <-chan struct{}
	written chan<- error
}

func (d delayedOversizedInput) Read([]byte) (int, error) { return 0, errors.New("WriteTo expected") }
func (d delayedOversizedInput) WriteTo(w io.Writer) (int64, error) {
	<-d.release
	n, e := w.Write(make([]byte, 4096))
	d.written <- e
	return int64(n), e
}

// Retired writers must be harmless even when their next action exceeds the old
// input budget, while another operation owns the shared connection.
func TestGuestRetiredOversizedStdinCannotCloseHarvest(t *testing.T) {
	for _, scripted := range []bool{true, false} {
		t.Run(map[bool]string{true: "scripted", false: "actual Serve"}[scripted], func(t *testing.T) {
			for _, finite := range []bool{true, false} {
				t.Run(map[bool]string{true: "delayed finite reader", false: "old live stdin"}[finite], func(t *testing.T) {
					root := t.TempDir()
					require.NoError(t, os.WriteFile(filepath.Join(root, "output"), []byte("harvest"), 0644))
					started := make(chan struct{})
					allow := make(chan struct{})
					g := testGates()
					g.ReserveFile = func(ctx context.Context, _ int64) error {
						close(started)
						select {
						case <-allow:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					l := testLimits(root)
					l.MaxInputBytes = 256
					var c *Client
					if scripted {
						c = scriptedCompletedClient(t, l, g)
					} else {
						c = testClient(t, l, g)
					}
					released := make(chan struct{})
					written := make(chan error, 1)
					req := toolsexec.Request{Command: []string{"/bin/sh", "-c", "exit 0"}}
					if finite {
						req.Stdin = delayedOversizedInput{released, written}
						_, e := c.Exec(context.Background(), req)
						require.NoError(t, e)
					} else {
						s, e := c.StreamExec(context.Background(), req)
						require.NoError(t, e)
						_, e = s.Wait()
						require.NoError(t, e)
						defer s.Close()
						go func() { <-released; _, e := s.Stdin.Write(make([]byte, 4096)); written <- e }()
					}
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					type outcome struct {
						data []byte
						err  error
					}
					harvest := make(chan outcome, 1)
					go func() { data, e := c.GetFile(ctx, "output"); harvest <- outcome{data, e} }()
					<-started
					close(released)
					require.Error(t, <-written)
					close(allow)
					got := <-harvest
					require.NoError(t, got.err)
					require.Equal(t, "harvest", string(got.data))
					require.NoError(t, c.Health(ctx))
				})
			}
		})
	}
}

func TestGuestExitDoesNotWaitForUnconsumedStdin(t *testing.T) {
	c := testClient(t, testLimits(t.TempDir()), testGates())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, e := c.StreamExec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "exit 0"}})
	require.NoError(t, e)
	defer s.Close()
	r, e := s.Wait()
	require.NoError(t, e)
	require.Equal(t, int32(0), r.ExitCode)
}

// A scripted trusted peer isolates client retirement from subprocess plumbing.
func scriptedCompletedClient(t *testing.T, l Limits, g HostGates) *Client {
	t.Helper()
	a, b := net.Pipe()
	c, e := NewClient(a, "dispatch-1", l, g)
	require.NoError(t, e)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer b.Close()
		op, n, e := readHeader(b, l.MaxFrame)
		if e != nil || op != opExec {
			return
		}
		if _, e = readPayload(b, n); e != nil {
			return
		}
		if e = writeFrame(b, opExit, []byte("0"), l.MaxFrame); e != nil {
			return
		}
		for {
			op, n, e = readHeader(b, l.MaxFrame)
			if e != nil {
				return
			}
			if _, e = readPayload(b, n); e != nil {
				return
			}
			switch op {
			case opGet:
				if e = writeFrame(b, opFileSize, sizeBytes(7), l.MaxFrame); e == nil {
					e = writeFrame(b, opFileData, []byte("harvest"), l.MaxFrame)
				}
				if e == nil {
					e = writeFrame(b, opFileEnd, nil, l.MaxFrame)
				}
			case opHealth:
				e = writeFrame(b, opOK, nil, l.MaxFrame)
			default:
				return
			}
			if e != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = c.Close()
		_ = b.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("scripted peer did not stop")
		}
	})
	return c
}

// An 8GiB aggregate quota must not permit a single huge buffered allocation.
// The peer advertises only a size: no large payload or allocation is needed.
func TestGuestBufferedGetRejectsHugeLogicalFile(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	l := testLimits(t.TempDir())
	l.MaxFileBytes = 8 << 30
	g := testGates()
	reserved := false
	g.ReserveFile = func(context.Context, int64) error { reserved = true; return nil }
	c, e := NewClient(a, "stable", l, g)
	require.NoError(t, e)
	defer c.Close()
	go func() {
		_, n, e := readHeader(b, l.MaxFrame)
		if e != nil {
			return
		}
		if _, e = readPayload(b, n); e != nil {
			return
		}
		_ = writeFrame(b, opFileSize, sizeBytes((64<<20)+1), l.MaxFrame)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, e = c.GetFile(ctx, "large")
	require.ErrorIs(t, e, ErrFileTooLarge)
	require.False(t, reserved)
	require.Equal(t, int64(64<<20), c.MaxBufferedFileBytes())
}
func TestGuestBufferedPutRejectsBeforeReservation(t *testing.T) {
	l := testLimits(t.TempDir())
	l.MaxFileBytes = 3
	g := testGates()
	reserved := false
	g.ReserveFile = func(context.Context, int64) error { reserved = true; return nil }
	c := testClient(t, l, g)
	require.Equal(t, int64(3), c.MaxBufferedFileBytes())
	require.ErrorIs(t, c.PutFile(context.Background(), "large", []byte("four")), ErrFileTooLarge)
	require.False(t, reserved)
	require.NoError(t, c.PutFile(context.Background(), "valid", []byte("yes")))
}
