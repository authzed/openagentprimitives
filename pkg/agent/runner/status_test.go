package runner_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s), "AddToScheme")
	return s
}

func newFakeClientWithSession(t *testing.T) (client.Client, *spiceboxv1alpha1.AgentSession) {
	t.Helper()
	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default", Generation: 1},
		Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "ac"},
	}
	c := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(sess).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
		Build()
	return c, sess
}

func TestPatchProgress(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.PatchProgress(ctx, runner.Progress{
		TurnCount: 3, InputTokens: 100, OutputTokens: 50, ToolCallCount: 4,
	}), "PatchProgress")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after PatchProgress")
	require.NotNil(t, out.Status.Progress, "Progress must be set")
	assert.Equal(t, int32(3), out.Status.Progress.TurnCount)
	assert.Equal(t, int64(100), out.Status.Progress.InputTokens)
}

func TestPatchRunDuration(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.PatchRunDuration(ctx, 90*time.Second, time.Hour), "PatchRunDuration")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after PatchRunDuration")
	require.NotNil(t, out.Status.RunDuration, "RunDuration must be set")
	assert.Equal(t, 90*time.Second, out.Status.RunDuration.Duration)
	require.NotNil(t, out.Status.EnforcedMaxDuration, "EnforcedMaxDuration must be set with a cap")
	assert.Equal(t, time.Hour, out.Status.EnforcedMaxDuration.Duration)

	// A pod enforcing no cap clears the field rather than leaving a previous
	// pod's value for the operator's backstop to compare against.
	require.NoError(t, sp.PatchRunDuration(ctx, 2*time.Minute, 0), "PatchRunDuration without a cap")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after uncapped PatchRunDuration")
	assert.Nil(t, out.Status.EnforcedMaxDuration, "no cap: EnforcedMaxDuration cleared")
}

func TestWriteSucceeded(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.WriteSucceeded(ctx, spiceboxv1alpha1.AgentResult{Summary: "done"}),
		"WriteSucceeded")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after WriteSucceeded")
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseSucceeded, out.Status.Phase)
	require.NotNil(t, out.Status.Result, "Result must be set on success")
	assert.Equal(t, "done", out.Status.Result.Summary)
}

func TestWriteFailed(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.WriteFailed(ctx, spiceboxv1alpha1.ReasonAgentSessionStalled, "model gave up"),
		"WriteFailed")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after WriteFailed")
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, out.Status.Phase)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionStalled, out.Status.FailureReason)
}

// The operator folds the runner's RunnerTerminal event into phase=Failed
// without FailureReason or the Failed condition, and that fold can land before
// the runner's own WriteFailed. WriteFailed must then fill in the record the
// fold left out, and still never overwrite one another writer recorded.
func TestWriteFailed_AfterTerminalPhase(t *testing.T) {
	const reason, message = spiceboxv1alpha1.ReasonIdentityChoiceFailed, "session start halted: identity_choice_unavailable"
	crashed := metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionFailed, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonAgentSessionRunnerCrash, Message: "runner restarted 3 times",
		LastTransitionTime: metav1.Now(),
	}
	cases := []struct {
		name        string
		phase       string
		failure     string
		conds       []metav1.Condition
		wantFailure string
		wantCond    *metav1.Condition // nil: no Failed condition
	}{
		{name: "operator folded Failed first: reason and condition filled in",
			phase: spiceboxv1alpha1.AgentSessionPhaseFailed, wantFailure: reason,
			wantCond: &metav1.Condition{Reason: reason, Message: message}},
		{name: "failure already recorded by another writer: left as it was",
			phase: spiceboxv1alpha1.AgentSessionPhaseFailed, failure: spiceboxv1alpha1.ReasonAgentSessionRunnerCrash,
			conds: []metav1.Condition{crashed}, wantFailure: spiceboxv1alpha1.ReasonAgentSessionRunnerCrash,
			wantCond: &metav1.Condition{Reason: crashed.Reason, Message: crashed.Message}},
		{name: "already Succeeded: no failure record written",
			phase: spiceboxv1alpha1.AgentSessionPhaseSucceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, sess := newFakeClientWithSession(t)
			ctx := context.Background()
			sess.Status.Phase = tc.phase
			sess.Status.FailureReason = tc.failure
			sess.Status.Conditions = tc.conds
			require.NoError(t, c.Status().Update(ctx, sess), "seed the terminal status")

			sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
			require.NoError(t, sp.WriteFailed(ctx, reason, message), "WriteFailed")

			var out spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after WriteFailed")
			assert.Equal(t, tc.phase, out.Status.Phase, "a terminal phase is never changed")
			assert.Equal(t, tc.wantFailure, out.Status.FailureReason)
			got := findCondition(out.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
			if tc.wantCond == nil {
				assert.Nil(t, got, "no Failed condition")
				return
			}
			require.NotNil(t, got, "Failed condition")
			assert.Equal(t, metav1.ConditionTrue, got.Status)
			assert.Equal(t, tc.wantCond.Reason, got.Reason)
			assert.Equal(t, tc.wantCond.Message, got.Message)
		})
	}
}

func TestAppendRunnerNote(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.AppendRunnerNote(ctx, "stale runner exiting"), "AppendRunnerNote")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after AppendRunnerNote")
	require.Len(t, out.Status.RunnerNotes, 1, "expected one runner note")
	assert.Equal(t, "stale runner exiting", out.Status.RunnerNotes[0].Message)
}

func TestPatchProgressTransitionsPhaseToRunning(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.PatchProgress(ctx, runner.Progress{TurnCount: 1}), "first PatchProgress")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after first PatchProgress")
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseRunning, out.Status.Phase)
	require.NotNil(t, out.Status.StartedAt, "StartedAt must be set on first progress write")
	first := out.Status.StartedAt.Time

	// Second call should preserve the original StartedAt and phase.
	require.NoError(t, sp.PatchProgress(ctx, runner.Progress{TurnCount: 2}), "second PatchProgress")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after second PatchProgress")
	require.NotNil(t, out.Status.StartedAt)
	assert.True(t, out.Status.StartedAt.Time.Equal(first),
		"StartedAt was overwritten: was %v, now %v", first, out.Status.StartedAt.Time)
}

func TestWriteSatisfiedSecretOutput(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	// First write: name "kubeconfig", handle "my-token" → secret key "session-s1-secrets".
	require.NoError(t, sp.WriteSatisfiedSecretOutput(ctx, "kubeconfig", "my-token", "session-s1-secrets"),
		"WriteSatisfiedSecretOutput (first)")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after first write")
	require.Len(t, out.Status.SatisfiedSecretOutputs, 1, "expected one entry after first write")
	assert.Equal(t, "kubeconfig", out.Status.SatisfiedSecretOutputs[0].Name)
	assert.Equal(t, "my-token", out.Status.SatisfiedSecretOutputs[0].Handle)
	assert.Equal(t, "session-s1-secrets", out.Status.SatisfiedSecretOutputs[0].SecretName)
	assert.NotNil(t, out.Status.SatisfiedSecretOutputs[0].WrittenAt, "WrittenAt must be set")

	// Second write with the same handle: must be idempotent — no duplicate appended.
	require.NoError(t, sp.WriteSatisfiedSecretOutput(ctx, "kubeconfig", "my-token", "session-s1-secrets"),
		"WriteSatisfiedSecretOutput (idempotent repeat)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after idempotent write")
	assert.Len(t, out.Status.SatisfiedSecretOutputs, 1,
		"duplicate write must not append a second entry")

	// Third write with a different handle: must append independently.
	require.NoError(t, sp.WriteSatisfiedSecretOutput(ctx, "token", "other-token", "session-s1-secrets"),
		"WriteSatisfiedSecretOutput (second distinct handle)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after second distinct write")
	assert.Len(t, out.Status.SatisfiedSecretOutputs, 2,
		"second distinct handle must produce a second entry")
	assert.Equal(t, "token", out.Status.SatisfiedSecretOutputs[1].Name)
}

func TestRecordObservedPin(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	pin1 := spiceboxv1alpha1.PinRecord{Kind: "mcp", Strength: "frozen", Digest: "sha256:aaaa"}
	require.NoError(t, sp.RecordObservedPin(ctx, "gh-tools", pin1), "RecordObservedPin (first)")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after first RecordObservedPin")
	require.Len(t, out.Status.ObservedPins, 1, "expected one entry after first write")
	assert.Equal(t, "gh-tools", out.Status.ObservedPins[0].Name)
	assert.Equal(t, "sha256:aaaa", out.Status.ObservedPins[0].Pin.Digest)

	// Upsert: same name updates the existing entry rather than appending.
	pin1updated := spiceboxv1alpha1.PinRecord{Kind: "mcp", Strength: "frozen", Digest: "sha256:bbbb"}
	require.NoError(t, sp.RecordObservedPin(ctx, "gh-tools", pin1updated), "RecordObservedPin (upsert)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after upsert")
	require.Len(t, out.Status.ObservedPins, 1, "upsert must not append a second entry")
	assert.Equal(t, "sha256:bbbb", out.Status.ObservedPins[0].Pin.Digest, "upsert must update the existing digest")

	// Different name appends independently.
	pin2 := spiceboxv1alpha1.PinRecord{Kind: "mcp", Strength: "unpinned", Digest: "sha256:cccc"}
	require.NoError(t, sp.RecordObservedPin(ctx, "linear-tools", pin2), "RecordObservedPin (second name)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after second name write")
	assert.Len(t, out.Status.ObservedPins, 2, "second distinct name must produce a second entry")
}

func TestRecordSlotPin(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	pin1 := spiceboxv1alpha1.SlotPin{ResourceType: "github_repo", ResourceID: "owner/repo-a"}
	require.NoError(t, sp.RecordSlotPin(ctx, pin1), "RecordSlotPin (first)")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after first RecordSlotPin")
	require.Len(t, out.Status.SlotPins, 1, "expected one entry after first write")
	assert.Equal(t, "github_repo", out.Status.SlotPins[0].ResourceType)
	assert.Equal(t, "owner/repo-a", out.Status.SlotPins[0].ResourceID)
	assert.Empty(t, out.Status.SlotPins[0].MovedBy, "a first-fill pin carries no MovedBy")

	// Upsert (a MOVE): same ResourceType replaces the existing entry, carrying
	// MovedBy/MovedAt, rather than appending.
	movedAt := metav1.Now()
	pin1moved := spiceboxv1alpha1.SlotPin{
		ResourceType: "github_repo",
		ResourceID:   "owner/repo-b",
		MovedBy:      "phase-key-1",
		MovedAt:      &movedAt,
	}
	require.NoError(t, sp.RecordSlotPin(ctx, pin1moved), "RecordSlotPin (move)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after move")
	require.Len(t, out.Status.SlotPins, 1, "a move must not append a second entry")
	assert.Equal(t, "owner/repo-b", out.Status.SlotPins[0].ResourceID, "move must update the resource id")
	assert.Equal(t, "phase-key-1", out.Status.SlotPins[0].MovedBy)
	require.NotNil(t, out.Status.SlotPins[0].MovedAt)

	// Same-instance re-grant (no move metadata): the recorded MovedBy/MovedAt
	// must be PRESERVED, not clobbered back to a first-fill shape.
	require.NoError(t, sp.RecordSlotPin(ctx,
		spiceboxv1alpha1.SlotPin{ResourceType: "github_repo", ResourceID: "owner/repo-b"}),
		"RecordSlotPin (same-instance re-grant)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after same-instance re-grant")
	require.Len(t, out.Status.SlotPins, 1)
	assert.Equal(t, "phase-key-1", out.Status.SlotPins[0].MovedBy,
		"a same-instance re-grant must preserve MovedBy")
	require.NotNil(t, out.Status.SlotPins[0].MovedAt,
		"a same-instance re-grant must preserve MovedAt")

	// Different resource type appends independently.
	pin2 := spiceboxv1alpha1.SlotPin{ResourceType: "github_pr", ResourceID: "owner/repo#42"}
	require.NoError(t, sp.RecordSlotPin(ctx, pin2), "RecordSlotPin (second resource type)")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after second resource type write")
	assert.Len(t, out.Status.SlotPins, 2, "second distinct resource type must produce a second entry")
}

func TestSetAndClearAwaitingUserInput(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	p := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	require.NoError(t, p.SetAwaitingUserInput(ctx), "SetAwaitingUserInput")
	var s spiceboxv1alpha1.AgentSession
	require.NoError(t, p.Get(ctx, &s), "Get after SetAwaitingUserInput")
	assert.NotNil(t, s.Status.AwaitingUserInputSince, "set records a timestamp")

	require.NoError(t, p.ClearAwaitingUserInput(ctx), "ClearAwaitingUserInput")
	require.NoError(t, p.Get(ctx, &s), "Get after ClearAwaitingUserInput")
	assert.Nil(t, s.Status.AwaitingUserInputSince, "clear removes it")
}

func TestAppendActiveWidget_Appends(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	require.NoError(t, sp.AppendActiveWidget(ctx, spiceboxv1alpha1.WidgetRef{
		ArtifactID: "artifact-1", Tool: "mcpserver/widgets.render_form", RendererKind: "mcpui",
	}))

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out))
	require.Len(t, out.Status.ActiveWidgets, 1)
	assert.Equal(t, "artifact-1", out.Status.ActiveWidgets[0].ArtifactID)
	assert.Equal(t, "mcpserver/widgets.render_form", out.Status.ActiveWidgets[0].Tool)
	assert.Equal(t, "mcpui", out.Status.ActiveWidgets[0].RendererKind)

	require.NoError(t, sp.AppendActiveWidget(ctx, spiceboxv1alpha1.WidgetRef{ArtifactID: "artifact-2"}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out))
	require.Len(t, out.Status.ActiveWidgets, 2, "a second append must add, not replace")
	assert.Equal(t, "artifact-1", out.Status.ActiveWidgets[0].ArtifactID)
	assert.Equal(t, "artifact-2", out.Status.ActiveWidgets[1].ArtifactID)
}

func TestAppendActiveWidget_CapsAtMostRecentTen(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	for i := 0; i < 12; i++ {
		require.NoError(t, sp.AppendActiveWidget(ctx, spiceboxv1alpha1.WidgetRef{
			ArtifactID: fmt.Sprintf("artifact-%d", i),
		}))
	}

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out))
	require.Len(t, out.Status.ActiveWidgets, 10, "must cap at the most recent 10 entries")
	assert.Equal(t, "artifact-2", out.Status.ActiveWidgets[0].ArtifactID, "oldest entries must be dropped first")
	assert.Equal(t, "artifact-11", out.Status.ActiveWidgets[9].ArtifactID, "newest entry must be kept")
}

func TestAppendActiveWidget_Placement(t *testing.T) {
	ref := func(id, key string) spiceboxv1alpha1.WidgetRef {
		return spiceboxv1alpha1.WidgetRef{ArtifactID: id, Key: key}
	}
	var full, allKeyed []spiceboxv1alpha1.WidgetRef
	full = append(full, ref("dash", "k"))
	for i := range 9 {
		full = append(full, ref(fmt.Sprintf("chart-%d", i), ""))
	}
	for i := range 10 {
		allKeyed = append(allKeyed, ref(fmt.Sprintf("d%d", i), fmt.Sprintf("k%d", i)))
	}
	cases := []struct {
		name string
		have []spiceboxv1alpha1.WidgetRef
		add  spiceboxv1alpha1.WidgetRef
		want []string
	}{
		{name: "same key: takes the earlier one's position", have: []spiceboxv1alpha1.WidgetRef{ref("a", "k"), ref("b", "")}, add: ref("a2", "k"), want: []string{"a2", "b"}},
		{name: "different key: added last", have: []spiceboxv1alpha1.WidgetRef{ref("a", "k")}, add: ref("b", "k2"), want: []string{"a", "b"}},
		{name: "no key: never replaces another without one", have: []spiceboxv1alpha1.WidgetRef{ref("a", "")}, add: ref("b", ""), want: []string{"a", "b"}},
		{name: "full: the oldest one-off goes, not the dashboard before it", have: full, add: ref("new", ""),
			want: []string{"dash", "chart-1", "chart-2", "chart-3", "chart-4", "chart-5", "chart-6", "chart-7", "chart-8", "new"}},
		{name: "full, same key: replaced with nothing dropped", have: full, add: ref("dash2", "k"),
			want: []string{"dash2", "chart-0", "chart-1", "chart-2", "chart-3", "chart-4", "chart-5", "chart-6", "chart-7", "chart-8"}},
		{name: "full of keyed ones: the oldest goes", have: allKeyed, add: ref("new", ""),
			want: []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9", "new"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, sess := newFakeClientWithSession(t)
			sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
			ctx := context.Background()
			for _, w := range tc.have {
				require.NoError(t, sp.AppendActiveWidget(ctx, w))
			}
			require.NoError(t, sp.AppendActiveWidget(ctx, tc.add))

			var out spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out))
			var got []string
			for _, w := range out.Status.ActiveWidgets {
				got = append(got, w.ArtifactID)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAppendActiveWidget_UnaffectedByConcurrentFieldWrite(t *testing.T) {
	// A merge patch scoped to status.activeWidgets must not disturb a
	// different status field (e.g. runnerNotes) another writer set — mirrors
	// the "unincluded field is never re-sent" invariant setAwaitingUserInput
	// documents.
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	require.NoError(t, sp.AppendRunnerNote(ctx, "unrelated note"))
	require.NoError(t, sp.AppendActiveWidget(ctx, spiceboxv1alpha1.WidgetRef{ArtifactID: "artifact-1"}))

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out))
	require.Len(t, out.Status.RunnerNotes, 1, "activeWidgets write must not clobber runnerNotes")
	require.Len(t, out.Status.ActiveWidgets, 1)
}

func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

// TestWriteIdle covers the two reasons WriteIdle is called: a wait for a
// user follow-up message (AwaitingUserMsg) and a clean agent_work_complete.
// Both must land in Phase=Idle with the matching condition reason; the
// agent_work_complete case additionally carries a hard-coded user-facing
// message.
func TestWriteIdle(t *testing.T) {
	cases := []struct {
		name        string
		reason      string
		wantMessage string // "" → don't assert
	}{
		{
			name:   "AwaitingUserMsg reason: phase Idle + matching condition reason",
			reason: spiceboxv1alpha1.ReasonAgentSessionAwaitingUserMsg,
		},
		{
			name:        "AgentWorkComplete reason: phase Idle + reason + canonical message",
			reason:      spiceboxv1alpha1.ReasonAgentSessionAgentWorkComplete,
			wantMessage: "agent_work_complete called; session idle",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newFakeClientWithSession(t)
			key := client.ObjectKey{Namespace: "default", Name: "s1"}
			patcher := runner.NewStatusPatcher(c, key)
			ctx := context.Background()
			require.NoError(t, patcher.WriteIdle(ctx, tc.reason), "WriteIdle")

			got := &spiceboxv1alpha1.AgentSession{}
			require.NoError(t, c.Get(ctx, key, got), "Get after WriteIdle")
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseIdle, got.Status.Phase)
			idleCond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionIdle)
			require.NotNil(t, idleCond, "Idle condition must be set")
			assert.Equal(t, metav1.ConditionTrue, idleCond.Status)
			assert.Equal(t, tc.reason, idleCond.Reason)
			if tc.wantMessage != "" {
				assert.Equal(t, tc.wantMessage, idleCond.Message)
			}
		})
	}
}

func TestTerminalWriteIsIdempotent(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()
	require.NoError(t, sp.WriteSucceeded(ctx, spiceboxv1alpha1.AgentResult{Summary: "first"}),
		"WriteSucceeded (first)")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after WriteSucceeded")
	firstFinished := out.Status.FinishedAt
	require.NotNil(t, firstFinished, "FinishedAt must be set after WriteSucceeded")

	// Stale write attempt — should be ignored.
	require.NoError(t, sp.WriteFailed(ctx, "Stalled", "stale runner"), "stale WriteFailed")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after stale WriteFailed")
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseSucceeded, out.Status.Phase,
		"phase must be preserved against stale WriteFailed")
	require.NotNil(t, out.Status.Result, "Result must be preserved")
	assert.Equal(t, "first", out.Status.Result.Summary, "Result must not be overwritten")
	require.NotNil(t, out.Status.FinishedAt)
	assert.True(t, firstFinished.Time.Equal(out.Status.FinishedAt.Time),
		"FinishedAt was overwritten: was %v, now %v", firstFinished, out.Status.FinishedAt)
}

// TestPatchEstimatedCost_AccumulatesAcrossPods asserts the session cost is the
// SUM across pods, not the highest single-pod total: each pod upserts its own
// perPod entry and the aggregate is recomputed. The returned value is that
// aggregate.
func TestPatchEstimatedCost_AccumulatesAcrossPods(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	key := client.ObjectKeyFromObject(sess)
	ctx := context.Background()

	podA := runner.NewStatusPatcher(c, key).WithPod("pod-a")
	podB := runner.NewStatusPatcher(c, key).WithPod("pod-b")

	aggA, err := podA.PatchEstimatedCost(ctx, spiceboxv1alpha1.EstimatedSessionCost{
		AmountMicroUSD: 5_000_000, Currency: "USD", Model: "m1", PricingKnown: true,
		ByModel: []spiceboxv1alpha1.ModelCostBucket{{Model: "m1", AmountMicroUSD: 5_000_000, PricingKnown: true}},
	})
	require.NoError(t, err, "pod-a stamp")
	assert.Equal(t, int64(5_000_000), aggA.AmountMicroUSD, "first pod: aggregate = its own spend")

	aggB, err := podB.PatchEstimatedCost(ctx, spiceboxv1alpha1.EstimatedSessionCost{
		AmountMicroUSD: 3_000_000, Currency: "USD", Model: "m1", PricingKnown: true,
		ByModel: []spiceboxv1alpha1.ModelCostBucket{{Model: "m1", AmountMicroUSD: 3_000_000, PricingKnown: true}},
	})
	require.NoError(t, err, "pod-b stamp")
	assert.Equal(t, int64(8_000_000), aggB.AmountMicroUSD, "second pod: aggregate accumulates ($5 + $3)")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, key, &out), "Get after stamps")
	ec := out.Status.EstimatedCost
	require.NotNil(t, ec)
	assert.Equal(t, int64(8_000_000), ec.AmountMicroUSD, "session total = sum across pods")
	assert.Len(t, ec.PerPod, 2, "one perPod entry per pod")
	require.Len(t, ec.ByModel, 1, "same model merged into one aggregate bucket")
	assert.Equal(t, int64(8_000_000), ec.ByModel[0].AmountMicroUSD, "merged model bucket = $5 + $3")
}

// TestPatchEstimatedCost_WokenZeroPodPreservesTotal asserts a woken pod that
// made no LLM calls of its own writes a $0 entry for ITSELF and leaves earlier
// pods' spend intact — the clobber the old monotonic guard existed to prevent,
// now handled structurally by per-pod accumulation.
func TestPatchEstimatedCost_WokenZeroPodPreservesTotal(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	key := client.ObjectKeyFromObject(sess)
	ctx := context.Background()

	_, err := runner.NewStatusPatcher(c, key).WithPod("pod-a").PatchEstimatedCost(ctx,
		spiceboxv1alpha1.EstimatedSessionCost{
			AmountMicroUSD: 4_200_000, Currency: "USD", Model: "m1", PricingKnown: true,
			ByModel: []spiceboxv1alpha1.ModelCostBucket{{Model: "m1", AmountMicroUSD: 4_200_000, PricingKnown: true}},
		})
	require.NoError(t, err, "pod-a stamp")

	agg, err := runner.NewStatusPatcher(c, key).WithPod("pod-b").PatchEstimatedCost(ctx,
		spiceboxv1alpha1.EstimatedSessionCost{Currency: "USD", PricingKnown: false})
	require.NoError(t, err, "woken pod-b stamp")
	assert.Equal(t, int64(4_200_000), agg.AmountMicroUSD, "a pod that spent nothing must not wipe recorded spend")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, key, &out), "Get after stamps")
	assert.Equal(t, int64(4_200_000), out.Status.EstimatedCost.AmountMicroUSD)
	assert.Len(t, out.Status.EstimatedCost.PerPod, 2, "both pods recorded, even the zero one")
	assert.Len(t, out.Status.EstimatedCost.ByModel, 1, "breakdown stays consistent with the amount")
}

// TestPatchEstimatedCost_SamePodRestampIsIdempotent asserts a pod re-stamping
// (idle then completed) overwrites its OWN entry rather than adding twice.
func TestPatchEstimatedCost_SamePodRestampIsIdempotent(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	key := client.ObjectKeyFromObject(sess)
	ctx := context.Background()
	sp := runner.NewStatusPatcher(c, key).WithPod("pod-a")

	_, err := sp.PatchEstimatedCost(ctx, spiceboxv1alpha1.EstimatedSessionCost{
		AmountMicroUSD: 2_000_000, Currency: "USD", Model: "m1", PricingKnown: true,
	})
	require.NoError(t, err, "first (idle) stamp")

	agg, err := sp.PatchEstimatedCost(ctx, spiceboxv1alpha1.EstimatedSessionCost{
		AmountMicroUSD: 5_000_000, Currency: "USD", Model: "m1", PricingKnown: true,
	})
	require.NoError(t, err, "second (completed) stamp from the same pod")
	assert.Equal(t, int64(5_000_000), agg.AmountMicroUSD, "same pod overwrites its entry, not added twice")

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, key, &out), "Get after stamps")
	assert.Equal(t, int64(5_000_000), out.Status.EstimatedCost.AmountMicroUSD)
	assert.Len(t, out.Status.EstimatedCost.PerPod, 1, "one pod -> one entry, re-stamp overwrites")
}

// TestAppendRunnerNote_CapsOldestFirst asserts runnerNotes is bounded. Nothing
// prunes it, the CRD declares no maxItems, and every append re-sends the whole
// list in a merge patch.
func TestAppendRunnerNote_CapsOldestFirst(t *testing.T) {
	c, sess := newFakeClientWithSession(t)
	sp := runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess))
	ctx := context.Background()

	for i := 0; i < 40; i++ {
		require.NoError(t, sp.AppendRunnerNote(ctx, fmt.Sprintf("note-%d", i)), "AppendRunnerNote")
	}

	var out spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), &out), "Get after appends")
	assert.LessOrEqual(t, len(out.Status.RunnerNotes), 20,
		"runnerNotes must be bounded; every append re-sends the whole list")
	require.NotEmpty(t, out.Status.RunnerNotes)
	assert.Equal(t, "note-39", out.Status.RunnerNotes[len(out.Status.RunnerNotes)-1].Message,
		"the newest note must survive; the oldest are the ones dropped")
}
