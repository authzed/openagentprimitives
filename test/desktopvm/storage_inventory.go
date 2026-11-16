//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Counts remain nil until the corresponding complete, private inventory succeeds.
// Journal payloads (including ownership tokens) are never opened or reported.
type startupInventory struct {
	At                                           string
	JournalRecords, UnknownEntries, GuestEntries *int
	GuestsDirectoryAbsent                        *bool
	Error                                        string
}

func inventoryFile(fd int, name string, directory bool, mode os.FileMode) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if directory {
		flags |= unix.O_DIRECTORY
	}
	raw, err := unix.Openat(fd, name, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(raw), name)
	st, err := f.Stat()
	if err == nil {
		owner, ok := st.Sys().(*syscall.Stat_t)
		if !ok || owner.Uid != uint32(os.Getuid()) || st.Mode().Perm() != mode || (directory && !st.IsDir()) || (!directory && !st.Mode().IsRegular()) {
			err = fmt.Errorf("inventory entry must be owned, private and of expected type")
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func inventoryEntries(directory *os.File) ([]os.DirEntry, error) {
	entries, err := directory.ReadDir(1025)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > 1024 {
		return nil, fmt.Errorf("startup inventory exceeds entry limit")
	}
	return entries, nil
}

func observeStartupInventory(support string) (snapshot *startupInventory, err error) {
	snapshot = &startupInventory{At: time.Now().UTC().Format(time.RFC3339Nano)}
	defer func() {
		if err != nil {
			snapshot.Error = err.Error()
			if len(snapshot.Error) > 256 {
				snapshot.Error = snapshot.Error[:256]
			}
		}
	}()
	parent, err := inventoryFile(unix.AT_FDCWD, support, true, 0700)
	if err != nil {
		return snapshot, fmt.Errorf("startup inventory support: %w", err)
	}
	defer func() { err = errors.Join(err, parent.Close()) }()
	journal, err := inventoryFile(int(parent.Fd()), "execution-journal", true, 0700)
	if err != nil {
		return snapshot, fmt.Errorf("startup inventory journal: %w", err)
	}
	defer func() { err = errors.Join(err, journal.Close()) }()
	lock, err := inventoryFile(int(journal.Fd()), "lock", false, 0600)
	if err != nil {
		return snapshot, fmt.Errorf("startup inventory lock: %w", err)
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	entries, err := inventoryEntries(journal)
	if err != nil {
		return snapshot, fmt.Errorf("startup inventory journal read: %w", err)
	}
	records, unknown := 0, 0
	lockSeen := false
	recordName := regexp.MustCompile(`^[a-f0-9]{64}\.json$`)
	for _, entry := range entries {
		if entry.Name() == "lock" && entry.Type().IsRegular() {
			lockSeen = true
			continue
		}
		if recordName.MatchString(entry.Name()) && entry.Type().IsRegular() {
			records++
		} else {
			unknown++
		}
	}
	if !lockSeen {
		return snapshot, fmt.Errorf("startup inventory lock disappeared or changed type")
	}
	snapshot.JournalRecords = &records
	snapshot.UnknownEntries = &unknown
	if records != 0 || unknown != 0 {
		return snapshot, fmt.Errorf("startup inventory contains journal records or unknown entries")
	}
	guests, err := inventoryFile(int(parent.Fd()), "execution-journal-guests", true, 0700)
	if errors.Is(err, unix.ENOENT) {
		absent, count := true, 0
		snapshot.GuestsDirectoryAbsent = &absent
		snapshot.GuestEntries = &count
		return snapshot, nil
	}
	if err != nil {
		return snapshot, fmt.Errorf("startup inventory guests: %w", err)
	}
	defer func() { err = errors.Join(err, guests.Close()) }()
	entries, err = inventoryEntries(guests)
	if err != nil {
		return snapshot, fmt.Errorf("startup inventory guests read: %w", err)
	}
	absent, count := false, len(entries)
	snapshot.GuestsDirectoryAbsent = &absent
	snapshot.GuestEntries = &count
	if count != 0 {
		return snapshot, fmt.Errorf("startup inventory contains residual guest entries")
	}
	return snapshot, nil
}
