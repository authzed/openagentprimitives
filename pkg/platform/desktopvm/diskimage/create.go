// Package diskimage materializes private writable disks from opened pristine files.
package diskimage

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
)

type Policy uint8

const (
	PreferClone Policy = iota
	RequireClone
)

type Method string

const (
	Clone Method = "clone"
	Copy  Method = "copy"
)

// Create creates destination exclusively, returning a caller-owned read/write file
// positioned at zero. It never closes or changes the offset of source. The caller
// remains responsible for integrity validation, syncing, and closing the result.
// maxBytes must be positive and allow checked plus-one arithmetic. Both the
// initial source size and this caller ceiling bound fallback reads.
// An error after exclusive publication can leave the owned destination present
// with a closed, nil result; errors never authorize deleting a foreign path.
func Create(source *os.File, destination string, maxBytes int64, policy Policy) (*os.File, Method, error) {
	return create(source, destination, maxBytes, policy, cloneFile)
}

func create(source *os.File, destination string, maxBytes int64, policy Policy, clone func(*os.File, string) error) (out *os.File, method Method, err error) {
	if policy != PreferClone && policy != RequireClone {
		return nil, "", fmt.Errorf("invalid disk image policy")
	}
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, "", fmt.Errorf("invalid disk image byte ceiling")
	}
	if source == nil {
		return nil, "", fmt.Errorf("nil disk image source")
	}
	st, err := source.Stat()
	if err != nil {
		return nil, "", err
	}
	if !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > maxBytes {
		return nil, "", fmt.Errorf("invalid regular disk image size")
	}
	// The private directory owns every partial result, including a failed clone.
	// Link publishes exclusively: neither an occupied path nor a symlink is replaced.
	stageDir, err := os.MkdirTemp(filepath.Dir(destination), ".diskimage-")
	if err != nil {
		return nil, "", err
	}
	defer func() {
		err = errors.Join(err, os.RemoveAll(stageDir))
		if err != nil && out != nil {
			err = errors.Join(err, out.Close())
			out = nil
			method = ""
		}
	}()
	stage := filepath.Join(stageDir, "image")
	method = Clone
	if cloneErr := clone(source, stage); cloneErr != nil {
		if policy == RequireClone || !cloneUnsupported(cloneErr) {
			return nil, "", fmt.Errorf("clone disk image: %w", cloneErr)
		}
		// A failed clone may have left a partial file in our private directory.
		if removeErr := os.Remove(stage); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return nil, "", removeErr
		}
		out, err = os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, "", err
		}
		method = Copy
		_, err = io.Copy(out, io.NewSectionReader(source, 0, min(st.Size()+1, maxBytes+1)))
	} else {
		out, err = openWritableClone(stage)
	}
	if err != nil {
		return out, "", err
	}

	if err = out.Chmod(0600); err != nil {
		return out, method, err
	}
	actual, err := out.Stat()
	if err != nil {
		return out, method, err
	}
	if !actual.Mode().IsRegular() || actual.Size() != st.Size() || actual.Size() > maxBytes {
		return out, method, fmt.Errorf("materialized disk image size changed")
	}
	if _, err = out.Seek(0, io.SeekStart); err != nil {
		return out, method, err
	}
	if err = os.Link(stage, destination); err != nil {
		return out, method, fmt.Errorf("publish disk image: %w", err)
	}
	return out, method, nil
}

// openWritableClone normalizes only the new private clone, whose inherited mode
// may be read-only. Never request write access until its owned FD is mode0600.
func openWritableClone(path string) (*os.File, error) {
	readOnly, err := os.OpenFile(path, os.O_RDONLY|cloneNoFollow, 0)
	if err != nil {
		return nil, err
	}
	before, err := readOnly.Stat()
	if err == nil && !before.Mode().IsRegular() {
		err = fmt.Errorf("cloned image is not regular")
	}
	if err == nil {
		err = readOnly.Chmod(0600)
	}
	if err = errors.Join(err, readOnly.Close()); err != nil {
		return nil, err
	}
	writable, err := os.OpenFile(path, os.O_RDWR|cloneNoFollow, 0)
	if err != nil {
		return nil, err
	}
	after, err := writable.Stat()
	if err == nil && (!after.Mode().IsRegular() || !os.SameFile(before, after)) {
		err = fmt.Errorf("cloned image identity changed")
	}
	if err != nil {
		return nil, errors.Join(err, writable.Close())
	}
	return writable, nil
}
