//go:build darwin && arm64 && cgo

package vz

import (
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Only canonical fixed sampler records are retained from the untrusted console.
// Round is a coarse sample index, not a guest/host readiness timestamp.
type GuestStartupRecord struct {
	Round                     int
	Unit, Active, Sub, Result string
	ExitStatus                int
}

// GuestStartupProgressRecord is untrusted sampler evidence, not a readiness or
// termination assertion. ElapsedMillis=-1 means the guest clock was unavailable.
type GuestStartupProgressRecord struct {
	Phase         string
	Round         int
	ElapsedMillis int64
	Status        string
}
type GuestStartupObservation struct {
	// Counts describe only the existing capped read and fixed marker; they do
	// not establish that a unit booted, ran or replied to Health.
	ConsoleBytes, MarkerCount, NotAcceptedCount                  int
	Records                                                      [32]GuestStartupRecord
	Count                                                        int
	Pending, Unavailable, Dropped                                bool
	Progress                                                     [12]GuestStartupProgressRecord
	ProgressCount, ProgressMarkerCount, ProgressNotAcceptedCount int
	ProgressDropped                                              bool
	// Host read completion, including unchanged/empty content; not guest progress.
	LastSuccessfulReadUnixNano int64
}

func readGuestStartupRecords(reader io.Reader) (GuestStartupObservation, error) {
	var s GuestStartupObservation
	data, err := io.ReadAll(io.LimitReader(reader, 64<<10))
	if err != nil {
		return s, err
	}
	text := string(data)
	s.ConsoleBytes = len(data)
	s.MarkerCount = strings.Count(text, "APVMUNIT ")
	s.ProgressMarkerCount = strings.Count(text, "APVMPROGRESS ")
	lines := strings.Split(text, "\n")
	seen := [10][3]bool{}
	progressSeen := [12]bool{}
	bytes := 0
	for _, line := range lines[:len(lines)-1] {
		// Serial TTY output may map LF to CRLF. Remove exactly its one
		// terminal CR; embedded/repeated CR still fails canonical validation.
		line = strings.TrimSuffix(line, "\r")
		if len(line) > 160 {
			continue
		}
		f := strings.Split(line, " ")
		if len(f) == 6 && f[0] == "APVMPROGRESS" && f[1] == "1" {
			record, index, ok := parseGuestStartupProgress(f)
			if !ok {
				continue
			}
			if progressSeen[index] || s.ProgressCount >= len(s.Progress) || bytes+len(line)+1 > 8192 {
				s.ProgressDropped = true
				continue
			}
			progressSeen[index] = true
			bytes += len(line) + 1
			s.Progress[s.ProgressCount] = record
			s.ProgressCount++
			continue
		}
		if len(f) != 8 || f[0] != "APVMUNIT" || f[1] != "1" {
			continue
		}
		round, err := strconv.Atoi(f[2])
		if err != nil || round < 0 || round > 9 || strconv.Itoa(round) != f[2] {
			continue
		}
		unit := -1
		switch f[3] {
		case "docker":
			unit = 0
		case "import":
			unit = 1
		case "guest":
			unit = 2
		}
		if unit < 0 {
			continue
		}
		if !guestStartupEnum(f[4], "unknown active inactive activating deactivating failed reloading") ||
			!guestStartupEnum(f[5], "unknown dead running exited failed start start-pre start-post auto-restart stop stop-sigterm stop-sigkill stop-post final-sigterm final-sigkill") ||
			!guestStartupEnum(f[6], "unknown success exit-code signal core-dump timeout resources start-limit-hit protocol dependency oom-kill") {
			continue
		}
		status, err := strconv.Atoi(f[7])
		if err != nil || status < -1 || status > 255 || strconv.Itoa(status) != f[7] {
			continue
		}
		if seen[round][unit] || s.Count >= len(s.Records) || bytes+len(line)+1 > 8192 {
			s.Dropped = true
			continue
		}
		seen[round][unit] = true
		bytes += len(line) + 1
		s.Records[s.Count] = GuestStartupRecord{round, f[3], f[4], f[5], f[6], status}
		s.Count++
	}
	// Partial, malformed, duplicate and non-line-leading markers remain visible
	// only as counts. Arbitrary console bytes are never retained.
	s.NotAcceptedCount = s.MarkerCount - s.Count
	s.ProgressNotAcceptedCount = s.ProgressMarkerCount - s.ProgressCount
	return s, nil
}
func parseGuestStartupProgress(f []string) (GuestStartupProgressRecord, int, bool) {
	round, err := strconv.Atoi(f[3])
	if err != nil || round < 0 || round > 9 || strconv.Itoa(round) != f[3] {
		return GuestStartupProgressRecord{}, 0, false
	}
	elapsed, err := strconv.ParseInt(f[4], 10, 64)
	if err != nil || elapsed < -1 || elapsed > 120000 || strconv.FormatInt(elapsed, 10) != f[4] {
		return GuestStartupProgressRecord{}, 0, false
	}
	index := 0
	switch f[2] {
	case "start":
		if f[5] != "running" {
			return GuestStartupProgressRecord{}, 0, false
		}
	case "round":
		index = round + 1
		if f[5] != "running" {
			return GuestStartupProgressRecord{}, 0, false
		}
	case "end":
		index = 11
		if !guestStartupEnum(f[5], "complete terminated error") {
			return GuestStartupProgressRecord{}, 0, false
		}
	default:
		return GuestStartupProgressRecord{}, 0, false
	}
	return GuestStartupProgressRecord{f[2], round, elapsed, f[5]}, index, true
}
func guestStartupEnum(value, allowed string) bool {
	for _, v := range strings.Split(allowed, " ") {
		if value == v {
			return true
		}
	}
	return false
}

// The only disk reader is acceptance-only. Its caller also follows singleflight
// semantics so a blocked regular-file read never delays trusted termination.
type guestStartupPoll struct {
	mu      sync.Mutex
	pending bool
	last    GuestStartupObservation
}

func (p *guestStartupPoll) poll(fetch func() (GuestStartupObservation, error)) GuestStartupObservation {
	p.mu.Lock()
	if !p.pending {
		p.pending = true
		go func() {
			s, err := fetch()
			p.mu.Lock()
			defer p.mu.Unlock()
			if err != nil {
				p.last.Unavailable = true
			} else {
				s.LastSuccessfulReadUnixNano = time.Now().UnixNano()
				p.last = s
			}
			p.pending = false
		}()
	}
	s := p.last
	s.Pending = p.pending
	p.mu.Unlock()
	return s
}
