//go:build darwin && arm64 && cgo

package vz

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
)

// nativeStartIntent is evidence that this exact helper received the single Boot
// request. It is not physical identity or permission to expose guest transport.
type nativeStartIntent struct {
	Ownership desktopvm.Ownership
	Helper    processID
}

func persistNativeStart(o desktopvm.Ownership) error {
	r, e := loadDomain(o)
	if e != nil {
		return e
	}
	id, e := processIdentity(os.Getpid())
	if e != nil {
		return e
	}
	if !r.BootDispatched || r.Helper == nil || *r.Helper != id {
		return fmt.Errorf("native start helper/domain mismatch")
	}
	data, e := json.Marshal(nativeStartIntent{Ownership: o, Helper: id})
	if e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(o.Directory, "native-start.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	e = errors.Join(e, f.Sync(), f.Close())
	if e != nil {
		return e
	}
	d, e := os.Open(o.Directory)
	if e != nil {
		return e
	}
	return errors.Join(d.Sync(), d.Close())
}
func loadNativeStart(o desktopvm.Ownership) (nativeStartIntent, error) {
	var r nativeStartIntent
	f, e := os.OpenFile(filepath.Join(o.Directory, "native-start.json"), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if e != nil {
		return r, e
	}
	defer closeLogged(f)
	st, e := f.Stat()
	if e != nil {
		return r, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 64<<10 {
		return r, fmt.Errorf("invalid native start intent")
	}
	e = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&r)
	if e != nil {
		return r, e
	}
	if r.Ownership != o {
		return r, fmt.Errorf("native start ownership mismatch")
	}
	return r, nil
}
