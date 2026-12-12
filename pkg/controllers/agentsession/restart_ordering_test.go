package agentsession_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	_ "github.com/authzed/openagentprimitives/pkg/memory/kinds/all"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
	"github.com/authzed/openagentprimitives/pkg/platform/workspace"
)

// noopSnap is a Snapshotter stub for the plain (non-integration) unit
// build. The integration-tagged restart_envtest_test.go has its own
// recordingSnap; this file can't see it across build tags.
type noopSnap struct{}

func (noopSnap) Snapshot(_ context.Context, _ workspace.PVCRef, _ workspace.SnapshotHandle) error {
	return nil
}
func (noopSnap) Restore(_ context.Context, _ workspace.SnapshotHandle, _ workspace.PVCRef) error {
	return nil
}
func (noopSnap) GC(_ context.Context, _ workspace.SnapshotHandle) error { return nil }

// Done probes report instant completion — this stub launches no Jobs,
// and the ordering test asserts the seed/create sequence, not the copy.
func (noopSnap) SnapshotDone(_ context.Context, _ workspace.PVCRef, _ workspace.SnapshotHandle) (bool, error) {
	return true, nil
}
func (noopSnap) RestoreDone(_ context.Context, _ workspace.SnapshotHandle, _ workspace.PVCRef) (bool, error) {
	return true, nil
}

// TestReconcileRestart_SeedsChildMemoryBeforeReleasingTheChild pins the
// ordering invariant that keeps the restart fork from racing the child's
// runner, and from writing into a session it did not make.
//
// A forked child's memory must be fully seeded (parent prefix copied + the
// edited inbox turn appended) before the child's runner can start, because a
// zero-latency runner (the in-process e2e factory; under load, a real pod)
// reads its memory, finds it empty, and writes its own turn-0 from
// Spec.Prompt. Since `turn` is an append-only kind with deterministic IDs
// (turn-000000-inbox), the reconciler's prefix copy then collides on that ID
// with ErrAppendOnlyConflict and the whole fork aborts.
//
// It must equally NOT be written before the child CR is created: the memory
// scope is addressed by name alone, so a write ahead of the create lands in
// whatever session holds the name by then. So the child is created first,
// carrying the operator start hold (which withholds its runner), the seed is
// written, and only then is the hold released. The interceptor captures the
// child memory at the create (must be empty, and the create must carry the
// hold) and at the release (must be seeded).
func TestReconcileRestart_SeedsChildMemoryBeforeReleasingTheChild(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	const ns = "default"
	const parentName = "parent-restart"
	const childName = parentName + "-fk-test"

	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))

	mem := memory.NewLocal(inmem.NewBackend())
	parentScope := memory.Scope{Kind: "session", ID: ns + "/" + parentName}
	childScope := memory.Scope{Kind: "session", ID: ns + "/" + childName}

	// Parent transcript: a single turn-0 inbox ("first question") — the
	// prefix the fork copies into the child at cut turn 0.
	require.NoError(t, turn.NewAppender(mem, parentScope).Append(ctx, memory.Turn{
		Index: 0, Role: "inbox", CreatedAt: time.Unix(0, 0),
		Content: []memory.ContentBlock{{Type: "text", Text: "first question"}},
	}))

	childInbox := func(ctx context.Context) bool {
		turns, _ := turn.NewAppender(mem, childScope).ReadAll(ctx)
		for _, tn := range turns {
			if tn.Role == "inbox" {
				return true
			}
		}
		return false
	}
	var (
		sawChildCreate, createdHeld, memoryEmptyAtCreate bool
		sawRelease, seededAtRelease                      bool
	)

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
		Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if s, ok := obj.(*spiceboxv1alpha1.AgentSession); ok && s.Name == childName {
				sawChildCreate = true
				_, createdHeld = spiceboxv1alpha1.OperatorStartHold(s)
				all, qerr := mem.Query(ctx, memory.Query{Scope: childScope})
				memoryEmptyAtCreate = qerr == nil && len(all.Entries) == 0
			}
			return cl.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if s, ok := obj.(*spiceboxv1alpha1.AgentSession); ok && s.Name == childName {
				if _, held := spiceboxv1alpha1.OperatorStartHold(s); !held {
					sawRelease = true
					seededAtRelease = childInbox(ctx)
				}
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})

	parent := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name: parentName, Namespace: ns,
			Annotations: map[string]string{spiceboxv1alpha1.AnnotationStartedByCanonicalID: "user:alice"},
		},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			Class:  "demo",
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "first question"},
		},
		Status: spiceboxv1alpha1.AgentSessionStatus{
			Phase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
			// A class-level policy — the shape channelsd snapshots and the SpiceDB
			// writer parses ("<type>:<id>#<relation>").
			AppliedInteractPermission: "group:eng#member",
			PendingRestart: &spiceboxv1alpha1.PendingRestart{
				CutTurnIndex: 0, NewUserText: "edited question", TriggeredBy: "user:alice",
				RequestedAt: metav1.NewTime(time.Unix(1, 0)), TargetSessionName: childName,
			},
		},
	}
	armSignedRestart(t, parent)
	// The parent must exist in the client so the reconciler's status
	// patches (supersede, clear PendingRestart) resolve.
	require.NoError(t, base.Create(ctx, parent.DeepCopy()))
	// restartStarterAllowed (start_gate.go) resolves the parent's class before
	// any fork mode proceeds; this class carries no allowlist, so the gate is
	// transparent and the ordering assertion below is unaffected.
	require.NoError(t, base.Create(ctx, ungatedClass(ns, "demo")))

	r := &agentsession.Reconciler{
		Client:            c,
		RestartMemory:     mem,
		Snapshotter:       noopSnap{},
		AuthzGranter:      &fakeGranter{},
		ForkChecker:       fakeForkChecker{allow: true},
		DeniedLister:      fakeDeniedLister{},
		ForkNoticePublish: func(_ context.Context, _, _, _, _ string) error { return nil },
		PublisherKeys:     testMarkerKeys,
	}

	_, _, err := r.ReconcileRestart(ctx, parent)
	require.NoError(t, err, "fork must complete without an append-only conflict")

	require.True(t, sawChildCreate, "child session must have been created")
	assert.True(t, createdHeld, "the child must be created held, so its runner cannot start before the seed")
	assert.True(t, memoryEmptyAtCreate, "nothing may be written to the child's scope before its CR is created")
	require.True(t, sawRelease, "the child must be released once seeded")
	assert.True(t, seededAtRelease,
		"child memory inbox turn must be seeded BEFORE the hold is released — "+
			"otherwise the child runner races the prefix copy and the fork aborts")

	var child spiceboxv1alpha1.AgentSession
	require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: ns, Name: childName}, &child))
	_, held := spiceboxv1alpha1.OperatorStartHold(&child)
	assert.False(t, held, "the child must end released")

	// End state: the child carries the edited inbox turn.
	childTurns, err := turn.NewAppender(mem, childScope).ReadAll(ctx)
	require.NoError(t, err)
	sawEditedInbox := false
	for _, tn := range childTurns {
		if tn.Role == "inbox" && len(tn.Content) > 0 && tn.Content[0].Text == "edited question" {
			sawEditedInbox = true
		}
	}
	assert.True(t, sawEditedInbox, "child memory must contain the edited inbox turn")
}
