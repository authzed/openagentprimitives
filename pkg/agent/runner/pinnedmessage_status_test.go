package runner

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/openingsummary"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/triggerstatus"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	v1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
)

func TestRecomputePinnedMessage_OnlyWritesOnChange(t *testing.T) {
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	os, _ := openingsummary.TryFrom(sess)

	var writes []*v1alpha1.PinnedMessageStatus
	patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error { writes = append(writes, p); return nil }

	// hasOpening = true; not concluded; empty body -> in_progress, written once.
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 1, "identical state writes once")
	assert.Equal(t, v1alpha1.OpeningBadgeInProgress, writes[0].Badge)

	// Body change -> a second write.
	require.NoError(t, os.SetBody(context.Background(), "1 finding"))
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 2)
	assert.Equal(t, "1 finding", writes[1].Body)
}

// A triggered session whose agent finished without answering its trigger —
// bypassing trigger-status-concluded — must not leave its opening message
// reading "in progress". It reads "couldn't finish", with the gated reason in
// its own field: never in Body, which channel kinds render as trusted markup.
func TestRecomputePinnedMessage_DeclinedTriggerShowsCouldNotFinishWithReason(t *testing.T) {
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	os, _ := openingsummary.TryFrom(sess)
	require.NoError(t, os.SetBody(context.Background(), "Reviewing 1 file"))

	var writes []*v1alpha1.PinnedMessageStatus
	patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error { writes = append(writes, p); return nil }
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 1)
	assert.Equal(t, v1alpha1.OpeningBadgeInProgress, writes[0].Badge)

	ts, _ := triggerstatus.TryFrom(sess)
	require.NoError(t, ts.RecordDeclined(context.Background(), "Skipped: opened by an automation account <!channel>"))
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 2)
	assert.Equal(t, &v1alpha1.PinnedMessageStatus{
		Badge:  v1alpha1.OpeningBadgeCouldNotFinish,
		Reason: "Skipped: opened by an automation account <!channel>",
	}, writes[1], "the untrusted reason rides in Reason, and the stale progress body is gone")
}

// A real answer on the trigger outranks a decline: what the surface carries is
// what the opening message reports.
func TestRecomputePinnedMessage_ConcludedOutranksDeclined(t *testing.T) {
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	ts, _ := triggerstatus.TryFrom(sess)
	require.NoError(t, ts.RecordDeclined(context.Background(), "could not reach the repository"))
	require.NoError(t, ts.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))

	var got *v1alpha1.PinnedMessageStatus
	patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error { got = p; return nil }
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.NotNil(t, got)
	assert.Equal(t, v1alpha1.OpeningBadgeClean, got.Badge)
	assert.Empty(t, got.Reason)
}

// fastPinnedRetry shortens the retry backoff for one test.
func fastPinnedRetry(t *testing.T) {
	t.Helper()
	old := pinnedMessageRetryBackoff
	pinnedMessageRetryBackoff = time.Millisecond
	t.Cleanup(func() { pinnedMessageRetryBackoff = old })
}

// A transient failure of the decline's status write must not leave the
// projection at in_progress: nothing recomputes after the Idle park, and an
// Idle triggered session at in_progress renders "done".
func TestRecomputePinnedMessageWithRetry(t *testing.T) {
	fastPinnedRetry(t)
	cases := []struct {
		name      string
		failures  int
		wantErr   bool
		wantCalls int
		wantBadge v1alpha1.OpeningBadge
	}{
		{name: "first write fails: retried, could_not_finish lands", failures: 1, wantCalls: 2,
			wantBadge: v1alpha1.OpeningBadgeCouldNotFinish},
		{name: "every write fails: bounded, error returned, nothing remembered", failures: 100, wantErr: true,
			wantCalls: pinnedMessageAttempts},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
			ts, _ := triggerstatus.TryFrom(sess)
			require.NoError(t, ts.RecordDeclined(context.Background(), "automation PR"))

			calls := 0
			var landed *v1alpha1.PinnedMessageStatus
			patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error {
				calls++
				if calls <= tc.failures {
					return errors.New("apiserver unavailable")
				}
				landed = p
				return nil
			}
			err := recomputePinnedMessageWithRetry(context.Background(), sess, true, patch)
			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, lastPinnedFor(sess), "a write that never landed must not be remembered as applied")
			} else {
				require.NoError(t, err)
				require.NotNil(t, landed)
				assert.Equal(t, tc.wantBadge, landed.Badge)
			}
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

// pinnedFixture is a Loop over a fake cluster holding one triggered session,
// with a real StatusPatcher, so the status.pinnedMessage the cluster ends up
// holding is what is asserted — merge-patch semantics included.
type pinnedFixture struct {
	loop *Loop
	ts   *triggerstatus.Store
	c    client.Client
}

func newPinnedFixture(t *testing.T) *pinnedFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	obj := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "gh-sess", Namespace: "default"},
		Status:     v1alpha1.AgentSessionStatus{Phase: v1alpha1.AgentSessionPhaseRunning},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).
		WithStatusSubresource(&v1alpha1.AgentSession{}).Build()
	key := memory.NamespacedName{Namespace: "default", Name: "gh-sess"}
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	ts, ok := triggerstatus.TryFrom(sess)
	require.True(t, ok)
	return &pinnedFixture{
		loop: &Loop{
			Memory:            LocalMemoryAdapter(memory.NewLocal(inmem.NewBackend()), key),
			Status:            NewStatusPatcher(c, client.ObjectKeyFromObject(obj)),
			SessionKey:        key,
			SessionContext:    sess,
			HasSessionOpening: true,
		},
		ts: ts,
		c:  c,
	}
}

func (f *pinnedFixture) pinned(t *testing.T) *v1alpha1.PinnedMessageStatus {
	t.Helper()
	var got v1alpha1.AgentSession
	require.NoError(t, f.c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "gh-sess"}, &got))
	return got.Status.PinnedMessage
}

// A decline belongs to the round that made it. A message drained after it
// starts new work, and the pinned message must go back to "in progress" —
// with the old reason gone from the cluster object, not merely unset in the
// value the runner sent.
func TestDrainInbox_NewRoundClearsADecline(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	f := newPinnedFixture(t)
	require.NoError(t, f.ts.RecordDeclined(ctx, "automation PR"))
	require.NoError(t, f.loop.recomputeAndPatchPinnedMessage(ctx, f.loop.SessionContext, true))
	require.Equal(t, v1alpha1.OpeningBadgeCouldNotFinish, f.pinned(t).Badge, "fixture: the decline is showing")

	require.NoError(t, f.loop.Memory.Append(ctx, drainTextTurn(0, "inbox", "a new push")))
	f.loop.startTurnOnNextDrain()
	placed, _, err := f.loop.drainInbox(ctx, 0)
	require.NoError(t, err)
	require.Len(t, placed, 1)

	_, declined := f.ts.Declined()
	assert.False(t, declined, "new work clears the previous round's decline")
	assert.Equal(t, &v1alpha1.PinnedMessageStatus{Badge: v1alpha1.OpeningBadgeInProgress}, f.pinned(t),
		"back to in progress straight away, with no leftover reason")
}

// The Idle park settles the pinned message: a restarted runner that replayed a
// decline it never projected, or one whose per-turn write failed, still parks
// showing "couldn't finish" rather than leaving channelsd to render "done".
func TestIdleWithWakeRecheck_SettlesTheDeclineBeforeParking(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	f := newPinnedFixture(t)
	require.NoError(t, f.ts.RecordDeclined(ctx, "automation PR"))

	require.NoError(t, f.loop.idleWithWakeRecheck(ctx, v1alpha1.ReasonAgentSessionAgentWorkComplete))
	assert.Equal(t, &v1alpha1.PinnedMessageStatus{Badge: v1alpha1.OpeningBadgeCouldNotFinish, Reason: "automation PR"},
		f.pinned(t))
}

// setPinnedMessage replaces the projection: every field the new value leaves
// empty is cleared on the cluster object, including any added later. The key
// set is derived from the type's own JSON tags so a new field cannot be
// silently left out of the patch.
func TestSetPinnedMessage_ReplacesEveryField(t *testing.T) {
	ctx := context.Background()
	f := newPinnedFixture(t)
	full := &v1alpha1.PinnedMessageStatus{}
	rv := reflect.ValueOf(full).Elem()
	for i := 0; i < rv.NumField(); i++ {
		rv.Field(i).SetString("x")
	}
	require.NoError(t, f.loop.Status.setPinnedMessage(ctx, full))
	require.Equal(t, full, f.pinned(t), "fixture: every field set")

	require.NoError(t, f.loop.Status.setPinnedMessage(ctx, &v1alpha1.PinnedMessageStatus{Badge: v1alpha1.OpeningBadgeInProgress}))
	assert.Equal(t, &v1alpha1.PinnedMessageStatus{Badge: v1alpha1.OpeningBadgeInProgress}, f.pinned(t))
}
