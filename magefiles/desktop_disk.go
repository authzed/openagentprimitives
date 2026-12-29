//go:build mage

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/diskimage"
	"golang.org/x/sys/unix"
)

// desktopStageDiskImage materializes a trusted packaging input privately before
// replacing the destination. Existing read-only files and symlinks are never
// opened for writing. The initial source size bounds one materialization, without
// imposing a new capacity limit on configured desktop images.
func desktopStageDiskImage(src, dst string, mode os.FileMode, expectedSHA string) (method diskimage.Method, retErr error) {
	source, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() {
		if source != nil {
			retErr = errors.Join(retErr, source.Close())
		}
	}()
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() == math.MaxInt64 {
		return "", fmt.Errorf("invalid regular disk image size: %s", src)
	}
	parent := filepath.Dir(dst)
	stageDir, err := os.MkdirTemp(parent, ".desktop-disk-")
	if err != nil {
		return "", err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(stageDir)) }()
	stage := filepath.Join(stageDir, "image")
	out, method, err := diskimage.Create(source, stage, max(info.Size(), 1), diskimage.PreferClone)
	if err != nil {
		return method, err
	}
	defer func() {
		if out != nil {
			retErr = errors.Join(retErr, out.Close())
		}
	}()
	// The source may change between our stat and Create's stat. A digest, when
	// supplied, authorizes only the materialized bytes, never a reopened pathname.
	actual, err := out.Stat()
	if err != nil {
		return method, err
	}
	if actual.Size() != info.Size() {
		return method, fmt.Errorf("disk image size changed: %s", src)
	}
	if expectedSHA != "" {
		h := sha256.New()
		if _, err = io.Copy(h, io.NewSectionReader(out, 0, info.Size())); err != nil {
			return method, err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != expectedSHA {
			return method, fmt.Errorf("disk image digest mismatch %s: expected sha256:%s, got sha256:%s", src, expectedSHA, got)
		}
	}
	if err = out.Chmod(mode); err != nil {
		return method, err
	}
	err = errors.Join(out.Sync(), out.Close())
	out = nil
	if err != nil {
		return method, err
	}
	err = source.Close()
	source = nil
	if err != nil {
		return method, err
	}
	directory, err := os.Open(parent)
	if err != nil {
		return method, err
	}
	defer func() { retErr = errors.Join(retErr, directory.Close()) }()
	if err = os.Rename(stage, dst); err != nil {
		return method, err
	}
	// A late cleanup or sync failure can leave the new owned destination in place.
	// Never unlink dst on errors: another publisher may already have replaced it.
	return method, errors.Join(os.RemoveAll(stageDir), directory.Sync())
}
