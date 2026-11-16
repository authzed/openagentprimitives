package desktopvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// journal retains tombstones. Exhausting MaxRecords requires explicit operator
// retention work; silently forgetting attempts would permit replay.
type journal struct {
	mu     sync.Mutex
	closed bool
	dir    string
	lock   *os.File
}

func openJournal(dir string) (*journal, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("journal directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("journal must be a private real directory")
	}
	lockPath := filepath.Join(dir, "lock")
	if st, err := os.Lstat(lockPath); err == nil && (!st.Mode().IsRegular() || st.Mode().Perm() != 0600) {
		return nil, fmt.Errorf("invalid journal lock")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &journal{dir: dir, lock: f}, nil
}
func (j *journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	return j.lock.Close()
}
func (j *journal) save(r Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return fmt.Errorf("journal closed")
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(j.dir, "pending-")
	if err != nil {
		return err
	}
	name := f.Name()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return errors.Join(err, os.Remove(name))
	}
	if err = os.Rename(name, filepath.Join(j.dir, string(r.Ownership.Handle)+".json")); err != nil {
		return errors.Join(err, os.Remove(name))
	}
	d, err := os.Open(j.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
func (j *journal) load(max int) ([]Record, error) {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, err
	}
	var records []Record
	var problems error
	for _, e := range entries {
		if e.Name() == "lock" {
			continue
		}
		if !strings.HasSuffix(e.Name(), ".json") {
			problems = errors.Join(problems, fmt.Errorf("unrecognized journal entry %q; manual reconciliation required", e.Name()))
			continue
		}
		if len(records) >= max {
			problems = errors.Join(problems, fmt.Errorf("journal exceeds record limit"))
			continue
		}
		path := filepath.Join(j.dir, e.Name())
		st, err := os.Lstat(path)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 1<<20 {
			problems = errors.Join(problems, fmt.Errorf("unsafe journal record %q", e.Name()))
			continue
		}
		f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		var r Record
		dec := json.NewDecoder(io.LimitReader(f, 1<<20))
		dec.DisallowUnknownFields()
		err = dec.Decode(&r)
		var extra any
		if err == nil && dec.Decode(&extra) != io.EOF {
			err = fmt.Errorf("trailing journal content")
		}
		err = errors.Join(err, f.Close())
		if err == nil {
			err = r.Scope.Validate()
		}
		if err == nil && (r.Version != 1 || string(r.Ownership.Handle)+".json" != e.Name() || r.Ownership.Handle != attemptHandle(r.Scope) || r.Ownership.Token == "" || r.Ownership.Directory != filepath.Join(j.dir+"-guests", string(r.Ownership.Handle))) {
			err = fmt.Errorf("journal identity mismatch")
		}
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		records = append(records, r)
	}
	// Unknown guest directories cannot safely be classified as owned. Never delete
	// or signal by guess; block admission while preserving all evidence.
	guests, err := os.ReadDir(j.dir + "-guests")
	if err != nil && !os.IsNotExist(err) {
		problems = errors.Join(problems, err)
	}
	known := map[string]bool{}
	for _, r := range records {
		known[string(r.Ownership.Handle)] = true
	}
	for _, e := range guests {
		if !known[e.Name()] {
			problems = errors.Join(problems, fmt.Errorf("untracked guest directory %q", e.Name()))
		}
	}
	return records, problems
}
