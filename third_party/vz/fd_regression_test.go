//go:build darwin && vzfdregression

package vz

import (
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
	"time"
)

func fdRegressionCheckOpen(fd int) error {
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// Catches closing the native owner's descriptor during successful conversion.
// It exercises the actual ObjC getter, production converter, os.File, and net.Conn.
func TestFDRegressionSocketKeepsNativeOwnerOpen(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(pair[1])
	owner := fdRegressionNewOwner(pair[0])
	ownerReleased := false
	defer func() {
		if !ownerReleased {
			fdRegressionReleaseOwner(owner)
		}
	}()
	if !fdRegressionOwnerHasOriginal(owner) {
		t.Fatal("fixture could not establish original socket identity")
	}

	conn, err := newVirtioSocketConnection(owner)
	if err != nil {
		t.Fatalf("convert socket: %v", err)
	}
	defer conn.Close()
	if !fdRegressionOwnerHasOriginal(owner) {
		t.Fatal("native-owned descriptor prematurely closed or replaced by conversion")
	}
	if conn.SourcePort() != 12345 || conn.DestinationPort() != 5053 {
		t.Fatalf("connection ports changed: source=%d destination=%d", conn.SourcePort(), conn.DestinationPort())
	}

	// Native owner disposal must close its original, leaving Go's duplicate usable.
	fdRegressionReleaseOwner(owner)
	ownerReleased = true
	if err := fdRegressionCheckOpen(pair[0]); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("native owner did not close its descriptor: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Write(pair[1], []byte("from-native-peer")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("from-native-peer"))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "from-native-peer" {
		t.Fatalf("peer-to-Go communication after owner disposal: %q, %v", buf, err)
	}
	if _, err := conn.Write([]byte("from-Go")); err != nil {
		t.Fatal(err)
	}
	buf = make([]byte, len("from-Go"))
	n, err := syscall.Read(pair[1], buf)
	if err != nil || string(buf[:n]) != "from-Go" {
		t.Fatalf("Go-to-peer communication after owner disposal: %q, %v", buf[:n], err)
	}
}

// Catches closing the native owner's descriptor when net.FileConn rejects it.
func TestFDRegressionConversionErrorKeepsNativeOwnerOpen(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "owned-file")
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	owner := fdRegressionNewOwner(fd)
	defer fdRegressionReleaseOwner(owner)
	if !fdRegressionOwnerHasOriginal(owner) {
		t.Fatal("fixture could not establish original file identity")
	}
	conn, err := newVirtioSocketConnection(owner)
	if conn != nil {
		conn.Close()
		t.Fatal("non-socket unexpectedly converted")
	}
	if !errors.Is(err, syscall.ENOTSOCK) {
		t.Fatalf("want ENOTSOCK, got %v", err)
	}
	if !fdRegressionOwnerHasOriginal(owner) {
		t.Fatal("native-owned descriptor prematurely closed or replaced on conversion error")
	}
	if _, err := syscall.Write(fd, []byte("owner-still-usable")); err != nil {
		t.Fatalf("native descriptor unusable after rejected conversion: %v", err)
	}
}

func TestFDRegressionInvalidNativeDescriptorReturnsError(t *testing.T) {
	owner := fdRegressionNewOwner(-1)
	defer fdRegressionReleaseOwner(owner)
	conn, err := newVirtioSocketConnection(owner)
	if conn != nil {
		conn.Close()
		t.Fatal("invalid descriptor unexpectedly converted")
	}
	if err == nil {
		t.Fatal("invalid descriptor must produce an error")
	}
}

// Replacing the integer with another live descriptor must never grant the
// fixture permission to close that replacement, including on failure cleanup.
func TestFDRegressionCleanupPreservesReplacement(t *testing.T) {
	for _, kind := range []string{"socket", "file"} {
		t.Run(kind, func(t *testing.T) {
			var original, replacement, replacementPeer int
			if kind == "socket" {
				first, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer syscall.Close(first[1])
				second, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
				if err != nil {
					syscall.Close(first[0])
					t.Fatal(err)
				}
				defer syscall.Close(second[1])
				original, replacement = first[0], second[0]
				replacementPeer = second[1]
			} else {
				for i, target := range []*int{&original, &replacement} {
					f, err := os.CreateTemp(t.TempDir(), "identity")
					if err != nil {
						t.Fatal(err)
					}
					*target, err = syscall.Dup(int(f.Fd()))
					f.Close()
					if err != nil {
						if i != 0 {
							syscall.Close(original)
						}
						t.Fatal(err)
					}
				}
			}
			defer syscall.Close(replacement)
			owner := fdRegressionNewOwner(original)
			if !fdRegressionOwnerHasOriginal(owner) {
				fdRegressionReleaseOwner(owner)
				t.Fatal("fixture could not establish identity before replacement")
			}
			// Dup2 atomically substitutes an already-owned different resource at
			// the original integer, without a timing-dependent allocation race.
			if err := syscall.Dup2(replacement, original); err != nil {
				fdRegressionReleaseOwner(owner)
				t.Fatal(err)
			}
			stillOriginal := fdRegressionOwnerHasOriginal(owner)
			// This is also the release operation used by all early-error defers.
			fdRegressionReleaseOwner(owner)
			if stillOriginal {
				t.Error("fixture accepted a different resource as its original")
			}
			if err := fdRegressionCheckOpen(original); err != nil {
				t.Fatalf("fixture cleanup closed replacement %s descriptor: %v", kind, err)
			}
			payload := []byte("replacement-survived")
			if _, err := syscall.Write(original, payload); err != nil {
				t.Fatalf("replacement write after fixture cleanup: %v", err)
			}
			buf := make([]byte, len(payload))
			var n int
			var err error
			if kind == "socket" {
				n, err = syscall.Read(replacementPeer, buf)
			} else {
				n, err = syscall.Pread(replacement, buf, 0)
			}
			if err != nil || string(buf[:n]) != string(payload) {
				t.Fatalf("replacement resource changed after cleanup: %q, %v", buf[:n], err)
			}
			// No other owner is told about this duplicate number.
			if err := syscall.Close(original); err != nil {
				t.Fatal(err)
			}
		})
	}
}
