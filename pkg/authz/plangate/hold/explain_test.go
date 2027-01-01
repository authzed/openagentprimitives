package hold

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

func TestExplainObservedAppendAndClosure(t *testing.T) {
	root := closureSession("root", "", "")
	child := closureSession("child", "root", "root")
	root.UID, child.UID = "root-uid", "child-uid"
	c, mem, tripper := newTripFixture(t, 0, root, child)
	Setup(tripper)
	t.Cleanup(Teardown)
	ctx := memory.WithSystemApproval(context.Background(), "hold-explanation-test")
	put := func(sess *v1.AgentSession, id, useID, outcome string, sec int) {
		t.Helper()
		at := time.Unix(int64(sec), 0).UTC()
		data, err := json.Marshal(plangateaudit.Content{
			Event: plangateaudit.EventGateWouldDeny, Outcome: outcome, At: at, UseID: useID,
		})
		require.NoError(t, err)
		_, err = mem.Put(ctx, memory.Entry{Scope: scopeFor(sess), Kind: (plangateaudit.Kind{}).Name(),
			ID: "pgaud-" + id, Content: data, CreatedAt: at})
		require.NoError(t, err)
	}
	put(root, "before", "before", plangateaudit.OutcomeDenied, 1)
	put(child, "tied", "tied", plangateaudit.OutcomeDenied, 2)
	put(root, "reset", "reset", plangateaudit.OutcomeAllow, 2)
	put(child, "a", "a", plangateaudit.OutcomeDenied, 3)
	put(root, "b", "b", plangateaudit.OutcomeDenied, 4)
	// Enable the tripper after the history is present to exercise an observed
	// invocation with more eligible denials than the threshold.
	tripper.deps.Threshold = 2
	put(child, "c", "c", plangateaudit.OutcomeWouldDeny, 5)

	items := holdsIn(t, c)
	require.Len(t, items, 1)
	h := &items[0]
	require.Equal(t, root.Name, h.Spec.SessionRef.Name)
	got, related := ExplainObserved(h, scopeFor(child).ID, "pgaud-c")
	require.True(t, related)
	require.Equal(t, "triggering_append", got.CallRelation)
	require.Equal(t, "pending", got.Phase)
	require.NotNil(t, got.Replay)
	require.True(t, got.Replay.Complete)
	require.Equal(t, 3, got.Replay.Streak)
	require.Equal(t, 2, got.Replay.ClosureSize)
	require.Equal(t, []string{"d4", "d5", "d6"}, got.Replay.Candidates)
	require.Equal(t, [][]string{{"d4", "d5"}, {"d4", "d6"}, {"d5", "d6"}}, got.Replay.MinimalSets)
	require.Equal(t, got.Replay.Order[1].TimeGroup, got.Replay.Order[2].TimeGroup)
	t.Logf("hold %s, trigger %s, sufficient sets %v", got.Name, got.Replay.Trigger, got.Replay.MinimalSets)

	reset, related := ExplainObserved(h, scopeFor(child).ID, "pgaud-tied")
	require.True(t, related)
	require.Equal(t, "observed_input", reset.CallRelation)
	_, related = ExplainObserved(h, scopeFor(root).ID, "pgaud-c")
	require.False(t, related)
	h.Status.Phase = v1.SessionHoldPhaseReleased
	released, related := ExplainObserved(h, scopeFor(root).ID, "pgaud-b")
	require.True(t, related)
	require.Equal(t, v1.SessionHoldPhaseReleased, released.Phase)
	require.Equal(t, "contributing_denial", released.CallRelation)

	transplanted := h.DeepCopy()
	transplanted.Namespace, transplanted.Spec.SessionRef.Namespace = "other-ns", "other-ns"
	copied, related := ExplainObserved(transplanted, scopeFor(child).ID, "pgaud-c")
	require.False(t, related)
	require.Nil(t, copied.Replay)
	replacement := h.DeepCopy()
	replacement.OwnerReferences[0].UID = "new-root-uid"
	copied, related = ExplainObserved(replacement, scopeFor(child).ID, "pgaud-c")
	require.False(t, related)
	require.Nil(t, copied.Replay)

	var evidence tripEvidence
	require.NoError(t, json.Unmarshal([]byte(h.Annotations[evidenceAnnotation]), &evidence))
	for _, mutate := range []func(*tripEvidence){
		func(e *tripEvidence) { e.Incomplete = true },
		func(e *tripEvidence) { e.Trigger = "" },
		func(e *tripEvidence) { e.Rows[4].Call = e.Rows[3].Call },
		func(e *tripEvidence) { e.Rows[4].At = e.Rows[0].At },
		func(e *tripEvidence) { e.Streak++ },
	} {
		copy := evidence
		copy.Rows = append([]tripRow(nil), evidence.Rows...)
		mutate(&copy)
		corrupt := h.DeepCopy()
		data, err := json.Marshal(copy)
		require.NoError(t, err)
		corrupt.Annotations[evidenceAnnotation] = string(data)
		answer, ok := ExplainObserved(corrupt, scopeFor(child).ID, "pgaud-c")
		require.False(t, ok)
		require.Nil(t, answer.Replay)
		require.NotEmpty(t, answer.Limitation)
	}
	h.Annotations = nil
	old, _ := ExplainObserved(h, scopeFor(child).ID, "pgaud-c")
	require.Equal(t, "historical_hold_has_no_trip_snapshot", old.Limitation)
	h.Spec.Source = "manual"
	manual, _ := ExplainObserved(h, scopeFor(child).ID, "pgaud-c")
	require.Equal(t, "manual", manual.Source)
	require.Nil(t, manual.Replay)
}

func BenchmarkHoldReplay(b *testing.B) {
	e := tripEvidence{Threshold: 4, Streak: 8, ClosureSize: 2}
	for i := range 8 {
		e.Rows = append(e.Rows, tripRow{At: time.Unix(int64(i+1), 0), Entry: "entry", Scope: "scope",
			Call: "call", Outcome: plangateaudit.OutcomeDenied})
	}
	b.ReportAllocs()
	for b.Loop() {
		replayTrip(e)
	}
}
