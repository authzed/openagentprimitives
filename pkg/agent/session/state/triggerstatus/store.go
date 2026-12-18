// Package triggerstatus is the session-state Kind recording whether the EVENT
// that started this session has been answered on its own status surface.
//
// A session bound to a trigger with a status surface — a pull request's GitHub
// check run today — owes that surface an answer. Whether it has given one lived
// nowhere: a review agent could deliver its findings to the thread, end the
// round, and leave the pull request showing the work as still in progress
// forever. The completion requirement `trigger-status-concluded` is the reader;
// the two trigger-status meta tools are the sole writers.
//
// # Why a recorded fact rather than a live read
//
// channelkinds.TriggerSurface has no read-only query. Claim reports whether the
// trigger already carries an answer, but it also OPENS a claim when none
// exists — so asking the provider "was this concluded?" at agent_work_complete
// time would put a pull request into "in progress" as a side effect of a
// completion check, which is the exact symptom the requirement exists to
// prevent. The tools know the answer at the moment they get it; this is where
// they leave it.
//
// It is a state.Kind rather than a field on the runner so it replays: a resumed
// session must not demand an answer it already delivered.
//
// # The claimed target
//
// It also carries what the open claim is FOR (TriggerClaim.Target), from the
// claim to the conclusion that answers it. The two are separate tool calls with
// a whole review between them, and a trigger can move in that time — a push to
// the pull request changes its head — so the conclusion cannot simply re-locate
// the trigger and expect to land where the claim did.
package triggerstatus

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// KindName is the system_note discriminator and the registry key.
const KindName = "triggerstatus"

// noteVersion is the v field on the wrapped system_note. Bump it and add a
// migration in ReplayNote when the data shape changes. Still 1 after `claimed`
// joined the payload: the field is additive, and a version-1 note without it
// replays as "no open claim", which is what it meant when it was written.
const noteVersion = 1

// Store is one session's record of the answer its trigger carries.
//
// A single outcome, not a set: a trigger has exactly one status surface and
// that surface holds exactly one answer at a time. Whatever the provider ends
// up carrying after a second conclusion is what is recorded here — the new
// answer when it replaced the first, the first when the surface kept it
// (channelkinds.TriggerAnswerKeptError).
type Store struct {
	mu      sync.RWMutex
	outcome channelkinds.TriggerOutcome
	// claimed is the open claim's target, cleared once an answer is recorded.
	claimed string

	deps state.Deps
}

// NewStore is the factory invoked by the Kind.
func NewStore(deps state.Deps) *Store { return &Store{deps: deps} }

// Kind implements tool.StateStore.
func (*Store) Kind() string { return KindName }

// RecordConcluded marks this session's trigger answered with o and persists the
// fact as a system_note so a resumed session replays it.
//
// Called only AFTER the answer is actually on the surface — because this
// session's conclude call succeeded, or because a claim reported the surface
// already carried one. Recording an answer that never landed would tell the
// completion gate a pull request was answered when it was not, which is worse
// than the gap it closes.
//
// The outcome is validated through the seam's own parser, so "concluded with
// nothing" is not a state this store can be put into: an empty or invented
// outcome would satisfy the gate without any answer existing.
//
// It also closes the open claim (Claimed returns "" afterwards). An answer ends
// the round that claimed, and a later round that concludes without claiming
// first must fall back to the trigger's current target, not inherit a target
// from a round that is already over.
func (s *Store) RecordConcluded(ctx context.Context, o channelkinds.TriggerOutcome) error {
	if _, err := channelkinds.ParseTriggerOutcome(string(o)); err != nil {
		return fmt.Errorf("record trigger conclusion: %w", err)
	}
	s.mu.Lock()
	unchanged := s.outcome == o && s.claimed == ""
	s.outcome = o
	s.claimed = ""
	d := s.snapshotLocked()
	s.mu.Unlock()

	if unchanged {
		return nil
	}
	return s.persistNote(ctx, d)
}

// RecordClaimed remembers what the claim just made is for — its
// TriggerClaim.Target — so the conclusion that answers it can address the same
// thing. An empty target clears it: a surface that reports none leaves the
// conclusion to locate the trigger itself.
func (s *Store) RecordClaimed(ctx context.Context, target string) error {
	s.mu.Lock()
	unchanged := s.claimed == target
	s.claimed = target
	d := s.snapshotLocked()
	s.mu.Unlock()

	if unchanged {
		return nil
	}
	return s.persistNote(ctx, d)
}

// Claimed returns the open claim's target, or "" when nothing is claimed.
func (s *Store) Claimed() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.claimed
}

// Concluded reports the answer this session's trigger carries, and whether it
// carries one at all. The outcome is returned alongside the bool so a reader
// can name the verdict rather than only its existence.
func (s *Store) Concluded() (channelkinds.TriggerOutcome, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outcome, s.outcome != ""
}

// noteData is this Kind's system_note payload shape.
//
// Full state rather than a delta, so the newest note is the whole truth.
type noteData struct {
	// Outcome is the answer the trigger carries; empty while it carries none.
	Outcome string `json:"outcome"`
	// Claimed is the open claim's target; empty when nothing is claimed.
	Claimed string `json:"claimed,omitempty"`
}

// snapshotLocked returns the note payload for the current state. Callers hold
// s.mu.
func (s *Store) snapshotLocked() noteData {
	return noteData{Outcome: string(s.outcome), Claimed: s.claimed}
}

func (s *Store) persistNote(ctx context.Context, d noteData) error {
	if s.deps.AppendSystemNote == nil {
		return nil // no-op in test fixtures / kubectl mode
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("marshal trigger-status note: %w", err)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return fmt.Errorf("unmarshal trigger-status note: %w", err)
	}
	return s.deps.AppendSystemNote(ctx, map[string]any{
		"kind": KindName,
		"v":    noteVersion,
		"data": data,
	})
}

// ReplayNote rebuilds the recorded state from a previously-emitted note.
//
// It accepts any non-empty outcome, unlike RecordConcluded, which validates
// against the closed set. The note was written by a build that had already
// validated it, and refusing a value a future build added would break resume on
// a downgrade for a fact that is only ever reported, never dispatched on.
//
// An empty outcome is legitimate only beside a claim — a trigger claimed and
// not yet answered. A note carrying neither is refused: no writer emits one,
// and replaying it would silently leave the session believing its trigger is
// unanswered when the log says otherwise.
func (s *Store) ReplayNote(payload json.RawMessage) error {
	var d noteData
	if err := json.Unmarshal(payload, &d); err != nil {
		return fmt.Errorf("decode trigger-status note: %w", err)
	}
	if d.Outcome == "" && d.Claimed == "" {
		return fmt.Errorf("trigger-status note carries neither an outcome nor a claim")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcome = channelkinds.TriggerOutcome(d.Outcome)
	s.claimed = d.Claimed
	return nil
}
