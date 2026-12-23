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

// TestStore_EveryRoundEndClosesTheClaimAcrossARestart: a new round must start
// with no claim, however the last one ended, and a restarted runner must agree.
// Otherwise a later round that concludes without claiming lands its verdict on
// the commit an earlier round claimed.
func TestStore_EveryRoundEndClosesTheClaimAcrossARestart(t *testing.T) {
	cases := []struct {
		name string
		end  func(context.Context, *triggerstatus.Store) error
	}{
		{"an answer closes the claim", func(ctx context.Context, s *triggerstatus.Store) error {
			return s.RecordConcluded(ctx, channelkinds.TriggerOutcomeClean)
		}},
		{"a decline closes the claim", func(ctx context.Context, s *triggerstatus.Store) error {
			return s.RecordDeclined(ctx, "automation PR")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &notesRecorder{}
			live := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})
			require.NoError(t, live.RecordClaimed(context.Background(), "first-round-commit"))
			require.NoError(t, tc.end(context.Background(), live))

			assert.Empty(t, live.Claimed(), "the round is over")
			assert.Empty(t, replay(t, rec).Claimed(), "and stays over after a restart")
		})
	}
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

// replay rebuilds a fresh store from every note rec captured, in order, the
// way a restarted runner's ReplayStateNotes does.
func replay(t *testing.T, rec *notesRecorder) *triggerstatus.Store {
	t.Helper()
	reg := state.NewRegistry(state.Deps{})
	for _, n := range rec.notes {
		raw, err := json.Marshal(n)
		require.NoError(t, err)
		matched, err := state.DispatchSystemNote(reg, raw)
		require.NoError(t, err)
		require.True(t, matched)
	}
	got, ok := reg.Get(triggerstatus.KindName)
	require.True(t, ok)
	return got.(*triggerstatus.Store)
}

// TestStore_DeclineSurvivesARestart: an agent that finished without answering
// its trigger leaves its (gated) reason on the record, and a restarted runner
// must still know — the pinned message is re-derived from this record, and a
// decline lost to a restart reads "done" for a session that did no work.
func TestStore_DeclineSurvivesARestart(t *testing.T) {
	rec := &notesRecorder{}
	s := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})
	_, declined := s.Declined()
	assert.False(t, declined, "a fresh session has declined nothing")

	require.NoError(t, s.RecordDeclined(context.Background(), "  pull request opened by an automation account  "))
	reason, declined := s.Declined()
	assert.True(t, declined)
	assert.Equal(t, "pull request opened by an automation account", reason)
	require.Len(t, rec.notes, 1, "a decline is persisted like a conclusion")

	reason, declined = replay(t, rec).Declined()
	assert.True(t, declined, "the restarted runner must still know the round was declined")
	assert.Equal(t, "pull request opened by an automation account", reason)

	_, done := s.Concluded()
	assert.False(t, done, "declining is not an answer on the trigger's own surface")
}

// TestStore_ClearedDeclineStaysClearedAcrossARestart: a new round clears the
// decline, and the clearing is persisted too, or a restart mid-way through the
// new round would put the old "couldn't finish" back over it.
func TestStore_ClearedDeclineStaysClearedAcrossARestart(t *testing.T) {
	rec := &notesRecorder{}
	s := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})
	require.NoError(t, s.RecordDeclined(context.Background(), "automation PR"))

	cleared, err := s.ClearDeclined(context.Background())
	require.NoError(t, err)
	assert.True(t, cleared)
	_, declined := s.Declined()
	assert.False(t, declined)

	_, declined = replay(t, rec).Declined()
	assert.False(t, declined, "the cleared decline must not come back on replay")

	cleared, err = s.ClearDeclined(context.Background())
	require.NoError(t, err)
	assert.False(t, cleared, "nothing to clear the second time")
	assert.Len(t, rec.notes, 2, "clearing nothing writes no note")
}

// A decline whose reason the leakage gate refused is still a decline: the
// round could not finish, it just cannot say why.
func TestStore_DeclineWithoutAShowableReasonStillStands(t *testing.T) {
	s := triggerstatus.NewStore(state.Deps{})
	require.NoError(t, s.RecordDeclined(context.Background(), "   "))
	reason, declined := s.Declined()
	assert.True(t, declined)
	assert.Empty(t, reason)
}

// A note written before declines were persisted carries only an outcome, and
// says nothing about a decline; a decline note carries no outcome and must not
// erase an answer already on record.
func TestStore_ReplayKeepsOutcomeAndDeclineIndependent(t *testing.T) {
	rec := &notesRecorder{}
	s := triggerstatus.NewStore(state.Deps{AppendSystemNote: rec.append})
	require.NoError(t, s.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))
	require.NoError(t, s.RecordDeclined(context.Background(), "later round declined"))

	r := replay(t, rec)
	outcome, done := r.Concluded()
	assert.True(t, done)
	assert.Equal(t, channelkinds.TriggerOutcomeClean, outcome)

	legacy := triggerstatus.NewStore(state.Deps{})
	require.NoError(t, legacy.ReplayNote(json.RawMessage(`{"outcome":"problems_found"}`)))
	_, declined := legacy.Declined()
	assert.False(t, declined)
	assert.Error(t, legacy.ReplayNote(json.RawMessage(`{"outcome":""}`)),
		"a note carrying neither an outcome nor a decline says nothing and is refused")
}
