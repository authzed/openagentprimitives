package agentsession_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	_ "github.com/authzed/openagentprimitives/pkg/memory/kinds/all"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
)

// sweepRecorder records every name the restart sweeps slot tuples under.
type sweepRecorder struct{ swept []string }

func (s *sweepRecorder) DeleteAgentSessionRelationships(context.Context, string, string) error {
	return nil
}
func (s *sweepRecorder) DeleteSlotGrants(_ context.Context, ns, name string) error {
	s.swept = append(s.swept, "slot:"+ns+"/"+name)
	return nil
}
func (s *sweepRecorder) DeleteDataSlotGrants(_ context.Context, ns, name string) error {
	s.swept = append(s.swept, "data:"+ns+"/"+name)
	return nil
}

// restartFixture is a parent with a signed restart marker naming childName,
// one turn of transcript, and the reconciler wired with a recording sweeper.
// The client stamps a creation time and UID on every create that lacks them,
// as the apiserver does: the restart keys its seed on the child's creation
// time.
type restartFixture struct {
	base    client.WithWatch
	c       client.Client
	mem     memory.Memory
	sweeper *sweepRecorder
	granter *fakeGranter
	parent  *spiceboxv1alpha1.AgentSession
	r       *agentsession.Reconciler
}

func newRestartFixture(t *testing.T, ctx context.Context, parentName, childName string, funcs interceptor.Funcs, markerOpts ...func(*spiceboxv1alpha1.PendingRestart)) *restartFixture {
	t.Helper()
	const ns = "default"
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	mem := memory.NewLocal(inmem.NewBackend())
	require.NoError(t, turn.NewAppender(mem, memory.Scope{Kind: "session", ID: ns + "/" + parentName}).Append(ctx, memory.Turn{
		Index: 0, Role: "inbox", CreatedAt: time.Unix(0, 0),
		Content: []memory.ContentBlock{{Type: "text", Text: "first question"}},
	}))
	base := interceptor.NewClient(
		fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).Build(),
		interceptor.Funcs{Create: stampLikeAPIServer})
	c := interceptor.NewClient(base, funcs)

	parent := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name: parentName, Namespace: ns, UID: types.UID("uid-" + parentName),
			Annotations: map[string]string{spiceboxv1alpha1.AnnotationStartedByCanonicalID: "user:alice"},
		},
		Spec: spiceboxv1alpha1.AgentSessionSpec{Class: "demo", Prompt: spiceboxv1alpha1.PromptSource{Inline: "first question"}},
		Status: spiceboxv1alpha1.AgentSessionStatus{
			Phase:                     spiceboxv1alpha1.AgentSessionPhaseSucceeded,
			AppliedInteractPermission: "group:eng#member",
			PendingRestart: &spiceboxv1alpha1.PendingRestart{
				CutTurnIndex: 0, NewUserText: "edited question", TriggeredBy: "user:alice",
				RequestedAt: metav1.NewTime(time.Unix(1, 0)), TargetSessionName: childName,
			},
		},
	}
	for _, opt := range markerOpts {
		opt(parent.Status.PendingRestart)
	}
	armSignedRestart(t, parent)
	require.NoError(t, base.Create(ctx, parent.DeepCopy()))
	require.NoError(t, base.Create(ctx, ungatedClass(ns, "demo")))

	sweeper := &sweepRecorder{}
	granter := &fakeGranter{}
	return &restartFixture{
		base: base, c: c, mem: mem, sweeper: sweeper, granter: granter, parent: parent,
		r: &agentsession.Reconciler{
			Client:            c,
			RestartMemory:     mem,
			Snapshotter:       noopSnap{},
			AuthzGranter:      granter,
			ForkChecker:       fakeForkChecker{allow: true},
			DeniedLister:      fakeDeniedLister{},
			ForkNoticePublish: func(_ context.Context, _, _, _, _ string) error { return nil },
			PublisherKeys:     testMarkerKeys,
			SpiceDBDeleter:    sweeper,
		},
	}
}

// stampLikeAPIServer sets the creation time and UID a create without them
// would get from the apiserver, which the fake client leaves empty.
func stampLikeAPIServer(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if ts := obj.GetCreationTimestamp(); ts.IsZero() {
		obj.SetCreationTimestamp(metav1.NewTime(time.Now().Truncate(time.Second)))
	}
	if obj.GetUID() == "" {
		obj.SetUID(types.UID("uid-" + obj.GetName()))
	}
	return cl.Create(ctx, obj, opts...)
}

func (f *restartFixture) childScopeEntries(t *testing.T, ctx context.Context, childName string) int {
	t.Helper()
	res, err := f.mem.Query(ctx, memory.Query{Scope: memory.Scope{Kind: "session", ID: "default/" + childName}})
	require.NoError(t, err)
	return len(res.Entries)
}

// A session can take the restart child's name between the restart's check
// and its create. Injected here at the create itself, which is the last moment
// it can happen: the create then finds the name taken. Nothing may have been
// written into that session's memory scope (its kinds are append-only, so a
// write could never be taken back) and none of its tuples may have been
// swept, whether the intruder is plainly unrelated or forges spec.forkedFrom
// to look like this parent's fork. Only a session carrying this restart's own
// start hold (which only the operator can set) is seeded or swept.
func TestReconcileRestart_SessionTakingTheNameBeforeTheCreateGetsNoWrites(t *testing.T) {
	cases := []struct {
		name       string
		forkedFrom func(parent string) string
		wantDenied bool
	}{
		{name: "unrelated session: restart refused, nothing written or swept",
			forkedFrom: func(string) string { return "some-other-session" }, wantDenied: true},
		{name: "session forging this parent in forkedFrom, no creator mark: restart refused, nothing written, swept or granted",
			forkedFrom: func(p string) string { return p }, wantDenied: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			const parentName, childName = "parent-race", "parent-race-fkabc123"
			injected := false
			f := newRestartFixture(t, ctx, parentName, childName, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if s, ok := obj.(*spiceboxv1alpha1.AgentSession); ok && s.Name == childName && !injected {
						injected = true
						intruder := &spiceboxv1alpha1.AgentSession{
							ObjectMeta: metav1.ObjectMeta{Name: childName, Namespace: "default", UID: "uid-intruder"},
							Spec: spiceboxv1alpha1.AgentSessionSpec{Class: "demo", ForkedFrom: tc.forkedFrom(parentName),
								Prompt: spiceboxv1alpha1.PromptSource{Inline: "not yours"}},
						}
						require.NoError(t, cl.Create(ctx, intruder))
					}
					return cl.Create(ctx, obj, opts...)
				},
			})

			_, _, err := f.r.ReconcileRestart(ctx, f.parent)
			require.NoError(t, err)
			require.True(t, injected, "the intruder must have been injected at the create")

			assert.Zero(t, f.childScopeEntries(t, ctx, childName), "nothing may be written into the intruder's memory scope")
			for _, s := range f.sweeper.swept {
				assert.NotContains(t, s, childName, "none of the intruder's tuples may be swept")
			}
			var intruder spiceboxv1alpha1.AgentSession
			require.NoError(t, f.base.Get(ctx, client.ObjectKey{Namespace: "default", Name: childName}, &intruder))
			assert.Equal(t, "not yours", intruder.Spec.Prompt.Inline, "the intruder is left as it was")
			_, held := spiceboxv1alpha1.OperatorStartHold(&intruder)
			assert.False(t, held)

			assert.Empty(t, f.granter.startedBy, "no permission may be copied onto the intruder")
			assert.Empty(t, f.granter.interactParts, "no permission may be copied onto the intruder")
			assert.Empty(t, f.granter.deniedUsers, "nothing may be written onto the intruder")
			if tc.wantDenied {
				var parent spiceboxv1alpha1.AgentSession
				require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
				c := meta.FindStatusCondition(parent.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRestartDenied)
				require.NotNil(t, c)
				assert.Equal(t, spiceboxv1alpha1.ReasonRestartTargetConflict, c.Reason)
				assert.Empty(t, parent.Status.SupersededBy)
			}
		})
	}
}

// A crash between the create and the release leaves the restart's child held
// with its seed possibly incomplete. The next reconcile of the parent (its
// marker is still there) finishes the seed, which is idempotent, and releases
// the child: nothing is stranded and nothing is written twice. Simulated by
// failing the release patch once.
//
// The retry must recognise the first pass's inbox turn as this child's own
// even when it is not byte-for-byte what the retry would write: when the text
// held a character the store cannot hold (stored as U+FFFD), and when the
// person re-submitted the same restart in between, which re-arms the marker
// with a new time but derives the same child.
func TestReconcileRestart_CrashBetweenCreateAndReleaseIsFinishedNextTime(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		rearmAfter bool
	}{
		{name: "plain text: the retry finishes the seed and releases the child", text: "edited question"},
		{name: "text with a NUL, stored as U+FFFD: the retry still finds its own seed", text: "edited\x00question"},
		{name: "marker re-armed with a new time before the retry: same child, its seed still found", text: "edited question", rearmAfter: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			const parentName, childName = "parent-crash", "parent-crash-fkabc123"
			failRelease := true
			f := newRestartFixture(t, ctx, parentName, childName, interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if s, ok := obj.(*spiceboxv1alpha1.AgentSession); ok && s.Name == childName && failRelease {
						if _, held := spiceboxv1alpha1.OperatorStartHold(s); !held {
							failRelease = false
							return assert.AnError
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}, func(pr *spiceboxv1alpha1.PendingRestart) { pr.NewUserText = tc.text })

			_, _, err := f.r.ReconcileRestart(ctx, f.parent)
			require.Error(t, err, "the first pass dies at the release")

			var child spiceboxv1alpha1.AgentSession
			require.NoError(t, f.base.Get(ctx, client.ObjectKey{Namespace: "default", Name: childName}, &child))
			_, held := spiceboxv1alpha1.OperatorStartHold(&child)
			require.True(t, held, "the child is left held, so its runner has not started")
			seeded := f.childScopeEntries(t, ctx, childName)
			require.Positive(t, seeded)

			var parent spiceboxv1alpha1.AgentSession
			require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
			require.NotNil(t, parent.Status.PendingRestart, "the marker survives the crash")
			if tc.rearmAfter {
				parent.Status.PendingRestart.RequestedAt = metav1.NewTime(time.Unix(500, 0))
				armSignedRestart(t, &parent)
				require.NoError(t, f.base.Status().Update(ctx, &parent))
				require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
			}
			_, _, err = f.r.ReconcileRestart(ctx, &parent)
			require.NoError(t, err, "the next pass finishes the restart")

			require.NoError(t, f.base.Get(ctx, client.ObjectKey{Namespace: "default", Name: childName}, &child))
			assert.True(t, child.DeletionTimestamp.IsZero(), "the restart's own child is not deleted")
			_, held = spiceboxv1alpha1.OperatorStartHold(&child)
			assert.False(t, held, "the child is released")
			assert.Equal(t, seeded, f.childScopeEntries(t, ctx, childName), "finishing the seed writes nothing twice")
			turns, err := turn.NewAppender(f.mem, memory.Scope{Kind: "session", ID: "default/" + childName}).ReadAll(ctx)
			require.NoError(t, err)
			inbox := 0
			for _, tn := range turns {
				if tn.Role == "inbox" && tn.Index == 1 {
					inbox++
				}
			}
			assert.Equal(t, 1, inbox, "one inbox turn, keyed by the child")
			require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
			assert.Equal(t, childName, parent.Status.SupersededBy)
			assert.Nil(t, meta.FindStatusCondition(parent.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRestartDenied),
				"the retry is not refused")
		})
	}
}

// A session forging spec.forkedFrom to name the parent, created by someone
// else under the restart's target name BEFORE the restart runs (so the
// restart finds it rather than racing it). forkedFrom is written by whoever
// creates a session, so it proves nothing: without the operator's creator
// mark for this parent the session gets none of the restart tail (no
// permission copy, no supersededBy), nothing is written into its memory or
// swept from its tuples, and the restart is refused with RestartTargetConflict.
func TestReconcileRestart_ForgedForkedFromGetsNoPermissionsOrSupersededBy(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	const parentName, childName = "parent-forged", "parent-forged-ic123456"
	f := newRestartFixture(t, ctx, parentName, childName, interceptor.Funcs{})
	require.NoError(t, f.base.Create(ctx, &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: childName, Namespace: "default", UID: "uid-forger"},
		Spec: spiceboxv1alpha1.AgentSessionSpec{Class: "demo", ForkedFrom: parentName,
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "not yours"}},
	}))

	_, _, err := f.r.ReconcileRestart(ctx, f.parent)
	require.NoError(t, err, "a refusal is a verdict, not an error to retry")

	assert.Empty(t, f.granter.startedBy, "no permission may be copied onto the forger")
	assert.Empty(t, f.granter.interactParts, "no permission may be copied onto the forger")
	assert.Empty(t, f.granter.deniedUsers, "nothing may be written onto the forger")
	assert.Zero(t, f.childScopeEntries(t, ctx, childName), "nothing may be written into the forger's memory")
	for _, s := range f.sweeper.swept {
		assert.NotContains(t, s, childName, "none of the forger's tuples may be swept")
	}
	var parent spiceboxv1alpha1.AgentSession
	require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
	assert.Empty(t, parent.Status.SupersededBy, "the parent must not be linked to the forger")
	c := meta.FindStatusCondition(parent.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRestartDenied)
	require.NotNil(t, c)
	assert.Equal(t, spiceboxv1alpha1.ReasonRestartTargetConflict, c.Reason)
	// The name is derived from the message text, so the same text would be
	// refused again: the person is told a different message is what works.
	assert.Contains(t, c.Message, "send a different message")
}

// The restart's own child, which carries the operator's creator mark for this
// parent, completes: permissions copied, parent superseded, child released
// with the mark kept.
func TestReconcileRestart_MarkedChildCompletes(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	const parentName, childName = "parent-real", "parent-real-fkabc123"
	f := newRestartFixture(t, ctx, parentName, childName, interceptor.Funcs{})

	_, _, err := f.r.ReconcileRestart(ctx, f.parent)
	require.NoError(t, err)

	var child spiceboxv1alpha1.AgentSession
	require.NoError(t, f.base.Get(ctx, client.ObjectKey{Namespace: "default", Name: childName}, &child))
	assert.True(t, spiceboxv1alpha1.CreatedBy(&child, spiceboxv1alpha1.OperatorStartHoldFor("AgentSession", f.parent.UID)),
		"the creator mark stays after the release")
	_, held := spiceboxv1alpha1.OperatorStartHold(&child)
	assert.False(t, held)
	assert.NotEmpty(t, f.granter.interactParts, "the parent's permissions reach its real child")
	var parent spiceboxv1alpha1.AgentSession
	require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
	assert.Equal(t, childName, parent.Status.SupersededBy)
}

// A pass that released the child and then failed later in the tail requeues,
// and the informer may not have seen the release yet: the cached child still
// shows the hold. Deciding from that copy would sweep the slot grants and pin
// of a child that is already running. The restart decides from an uncached
// read (APIReader) and, finding the child released, neither sweeps nor
// reseeds it. Covered on both routes to the child: the uncached lookup
// finding it, and the uncached lookup missing it so the create hits
// AlreadyExists and gets the stale cached copy back.
func TestReconcileRestart_StaleCachedHoldDoesNotSweepAReleasedChild(t *testing.T) {
	cases := []struct {
		name                string
		uncachedMissesFirst bool
	}{
		{name: "uncached lookup finds the released child: no sweep, no reseed, tail completes"},
		{name: "uncached lookup misses, create hits AlreadyExists with a stale cached copy: re-read, no sweep, no reseed, tail completes",
			uncachedMissesFirst: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			const parentName, childName = "parent-stale", "parent-stale-fkabc123"
			var f *restartFixture
			f = newRestartFixture(t, ctx, parentName, childName, interceptor.Funcs{
				// The cached client serves the child as it was before the release.
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := cl.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if s, ok := obj.(*spiceboxv1alpha1.AgentSession); ok && key.Name == childName {
						if s.Annotations == nil {
							s.Annotations = map[string]string{}
						}
						s.Annotations[spiceboxv1alpha1.AnnotationOperatorStartHold] = spiceboxv1alpha1.OperatorStartHoldFor("AgentSession", f.parent.UID)
					}
					return nil
				},
			})
			missed := false
			f.r.APIReader = interceptor.NewClient(f.base, interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.uncachedMissesFirst && key.Name == childName && !missed {
						missed = true
						return apierrors.NewNotFound(spiceboxv1alpha1.SchemeGroupVersion.WithResource("agentsessions").GroupResource(), key.Name)
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			})

			// The child an earlier pass created, seeded and released: marked, not held.
			mark := spiceboxv1alpha1.OperatorStartHoldFor("AgentSession", f.parent.UID)
			require.NoError(t, f.base.Create(ctx, &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{
					Name: childName, Namespace: "default", UID: "uid-child",
					Annotations: map[string]string{spiceboxv1alpha1.AnnotationOperatorCreatedBy: mark},
				},
				Spec: spiceboxv1alpha1.AgentSessionSpec{Class: "demo", ForkedFrom: parentName,
					Prompt: spiceboxv1alpha1.PromptSource{Inline: "edited question"}},
			}))

			_, _, err := f.r.ReconcileRestart(ctx, f.parent)
			require.NoError(t, err)

			assert.Equal(t, tc.uncachedMissesFirst, missed, "the route under test was taken")
			for _, s := range f.sweeper.swept {
				assert.NotContains(t, s, childName, "a released child's grants and pin must not be swept on a stale cached hold")
			}
			assert.Zero(t, f.childScopeEntries(t, ctx, childName), "a released child is not reseeded")
			var parent spiceboxv1alpha1.AgentSession
			require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
			assert.Equal(t, childName, parent.Status.SupersededBy, "the restart tail still completes")
		})
	}
}

// A restart child's name is derived from (parent, cut, text), and a session's
// memory outlives the session. So a deleted predecessor under the same name
// can have left an inbox turn at the cut, with the same text. Only this
// child's own inbox turn (stamped with its creation time) proves the seed
// already ran. Anything else
// refuses the restart visibly and deletes the held child it just created,
// rather than releasing the child into the predecessor's history.
func TestReconcileRestart_PredecessorHistoryAtTheCutRefusesTheRestart(t *testing.T) {
	cases := []struct {
		name string
		text string
		at   time.Time
		raw  json.RawMessage // when set, planted as the row's content instead of a turn
	}{
		{name: "same text, stamped by a predecessor created earlier: refused, held child deleted, scope untouched",
			text: "edited question", at: time.Unix(99, 0)},
		{name: "different text: refused, held child deleted, scope untouched",
			text: "something else", at: time.Unix(99, 0)},
		{name: "a row that does not decode as a turn: refused (not looped), held child deleted, scope untouched",
			at: time.Unix(99, 0), raw: json.RawMessage(`["not", "a", "turn"]`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			const parentName, childName = "parent-reuse", "parent-reuse-fkabc123"
			f := newRestartFixture(t, ctx, parentName, childName, interceptor.Funcs{})
			childScope := memory.Scope{Kind: "session", ID: "default/" + childName}
			if tc.raw != nil {
				_, err := f.mem.Put(ctx, memory.Entry{Scope: childScope, Kind: turn.KindName,
					ID: turn.EntryID(1, "inbox"), CreatedAt: tc.at, Content: tc.raw})
				require.NoError(t, err)
			} else {
				require.NoError(t, turn.NewAppender(f.mem, childScope).Append(ctx, memory.Turn{
					Index: 1, Role: "inbox", CreatedAt: tc.at,
					Content: []memory.ContentBlock{{Type: "text", Text: tc.text}},
				}))
			}
			before := f.childScopeEntries(t, ctx, childName)

			_, _, err := f.r.ReconcileRestart(ctx, f.parent)
			require.NoError(t, err, "a refusal is a verdict, not an error to retry")

			assert.Equal(t, before, f.childScopeEntries(t, ctx, childName), "nothing is written into the predecessor's scope")
			var child spiceboxv1alpha1.AgentSession
			err = f.base.Get(ctx, client.ObjectKey{Namespace: "default", Name: childName}, &child)
			if err == nil {
				assert.False(t, child.DeletionTimestamp.IsZero(), "the held child is deleted")
			} else {
				assert.True(t, apierrors.IsNotFound(err), "the held child is deleted: %v", err)
			}
			var parent spiceboxv1alpha1.AgentSession
			require.NoError(t, f.base.Get(ctx, client.ObjectKeyFromObject(f.parent), &parent))
			assert.Empty(t, parent.Status.SupersededBy)
			assert.Nil(t, parent.Status.PendingRestart, "the marker is cleared, so the restart does not loop")
			assert.Empty(t, f.granter.interactParts, "no permission is copied")
			c := meta.FindStatusCondition(parent.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRestartDenied)
			require.NotNil(t, c)
			assert.Equal(t, spiceboxv1alpha1.ReasonRestartTargetConflict, c.Reason)
			assert.Contains(t, c.Message, "Send a different message")
		})
	}
}
