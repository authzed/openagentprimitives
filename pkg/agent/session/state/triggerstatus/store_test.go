package triggerstatus_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/triggerstatus"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// notesRecorder captures the wrapped system_notes a Store emits.
type notesRecorder struct{ notes []map[string]any }

func (n *notesRecorder) append(_ context.Context, content map[string]any) error {
	n.notes = append(n.notes, content)
	return nil
}

func TestStore_UnansweredUntilSomethingRecordsAnAnswer(t *testing.T) {
	s := triggerstatus.NewStore(state.Deps{})

	_, done := s.Concluded()
	assert.False(t, done, "a fresh session's trigger carries no answer")

	require.NoError(t, s.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeProblemsFound))

	outcome, done := s.Concluded()
	assert.True(t, done)
	assert.Equal(t, channelkinds.TriggerOutcomeProblemsFound, outcome,
		"the recorded verdict is the one that was published, so a reader can name it")
}

// TestStore_RefusesAnOutcomeOutsideTheSeamsClosedSet: the store is what the
// completion gate reads, so "concluded with nothing" must not be a state it can
// be put into — that would satisfy the gate without an answer existing.
func TestStore_RefusesAnOutcomeOutsideTheSeamsClosedSet(t *testing.T) {
	cases := []struct {
		name    string
		outcome channelkinds.TriggerOutcome
	}{
		{name: "empty: not a verdict anyone reached", outcome: ""},
		{name: "invented: no kind can publish it", outcome: "looks_fine_to_me"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := triggerstatus.NewStore(state.Deps{})
			require.Error(t, s.RecordConcluded(context.Background(), tc.outcome))
			_, done := s.Concluded()
			assert.False(t, done, "a refused record must leave the trigger unanswered")
		})
	}
}

func TestStore_RepeatOfTheSameOutcomeWritesNoSecondNote(t *testing.T) {
	rec := &notesRecorder{}
	s := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})

	require.NoError(t, s.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))
	require.NoError(t, s.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))

	require.Len(t, rec.notes, 1, "re-recording the answer already held has nothing to persist")
	assert.Equal(t, "triggerstatus", rec.notes[0]["kind"], "the note must route back to this Kind on replay")
}

// TestStore_ReplayRebuildsAcrossResume is the durability claim the Kind exists
// for: a resumed session must not demand an answer it already delivered.
func TestStore_ReplayRebuildsAcrossResume(t *testing.T) {
	rec := &notesRecorder{}
	live := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})
	require.NoError(t, live.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))
	require.Len(t, rec.notes, 1)

	outcome, done := replayInto(t, rec).Concluded()
	assert.True(t, done, "the resumed session must know its trigger was already answered")
	assert.Equal(t, channelkinds.TriggerOutcomeClean, outcome)
}

// replayInto feeds every note rec captured through the framework's dispatch
// into a fresh registry, as a restarted runner's replay does, and returns the
// rebuilt Store.
func replayInto(t *testing.T, rec *notesRecorder) *triggerstatus.Store {
	t.Helper()
	resumed := state.NewRegistry(state.Deps{})
	for _, n := range rec.notes {
		raw, err := json.Marshal(n)
		require.NoError(t, err)
		matched, err := state.DispatchSystemNote(resumed, raw)
		require.NoError(t, err)
		require.True(t, matched, "the note must route to this Kind, not fall through")
	}
	store, ok := resumed.Get("triggerstatus")
	require.True(t, ok)
	rebuilt, ok := store.(*triggerstatus.Store)
	require.True(t, ok)
	return rebuilt
}

// TestStore_AnAnswerClosesTheClaim: the claimed target is carried from a claim
// to the conclusion that answers it, and no further. A later round that
// concludes without claiming must not inherit a target from a round already
// over, or its answer would land on the earlier round's commit.
func TestStore_AnAnswerClosesTheClaim(t *testing.T) {
	s := triggerstatus.NewStore(state.Deps{})
	assert.Empty(t, s.Claimed(), "a fresh session has claimed nothing")

	require.NoError(t, s.RecordClaimed(context.Background(), "claimed-commit"))
	assert.Equal(t, "claimed-commit", s.Claimed())

	require.NoError(t, s.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))
	assert.Empty(t, s.Claimed(), "recording the answer ends the claim it answered")
	outcome, done := s.Concluded()
	assert.True(t, done)
	assert.Equal(t, channelkinds.TriggerOutcomeClean, outcome)
}

// TestStore_ReplayRebuildsAnOpenClaim: a runner that restarts between the claim
// and the conclusion must still conclude onto what was claimed. A claim with no
// answer yet is the one note whose outcome is legitimately empty.
func TestStore_ReplayRebuildsAnOpenClaim(t *testing.T) {
	rec := &notesRecorder{}
	live := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})
	require.NoError(t, live.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))
	require.NoError(t, live.RecordClaimed(context.Background(), "second-round-commit"))
	require.NoError(t, live.RecordClaimed(context.Background(), "second-round-commit"))
	require.Len(t, rec.notes, 2, "re-recording the claim already held has nothing to persist")

	rebuilt := replayInto(t, rec)
	assert.Equal(t, "second-round-commit", rebuilt.Claimed(), "the open claim survives the restart")
	outcome, done := rebuilt.Concluded()
	assert.True(t, done, "and so does the earlier round's answer")
	assert.Equal(t, channelkinds.TriggerOutcomeClean, outcome)
}

// TestStore_ReplayRefusesANoteCarryingNothing: no writer emits a note with
// neither an outcome nor a claim, so one is corrupt, and replaying it as
// "unanswered" would contradict the log.
func TestStore_ReplayRefusesANoteCarryingNothing(t *testing.T) {
	s := triggerstatus.NewStore(state.Deps{})
	require.Error(t, s.ReplayNote(json.RawMessage(`{"outcome":""}`)))
	require.NoError(t, s.ReplayNote(json.RawMessage(`{"outcome":"clean"}`)),
		"a note written before claims were recorded still replays")
	assert.Empty(t, s.Claimed())
}
