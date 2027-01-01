package agentstatus

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func writeOwnedScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(sch))
	return sch
}

// sessionWithEffectiveSettings builds a channel-attached AgentSession whose
// status carries an operator-owned effectiveSettings snapshot (including the
// required reportSessionCost field). This mirrors a real parked session: the
// operator has stamped effectiveSettings, and channelsd is about to add its
// own approval-owned condition.
func sessionWithEffectiveSettings(t *testing.T) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	return &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: "default", ResourceVersion: "1"},
		Status: spiceboxv1alpha1.AgentSessionStatus{
			Phase: spiceboxv1alpha1.AgentSessionPhaseAwaitingCredentials,
			EffectiveSettings: &spiceboxv1alpha1.EffectiveSettings{
				Model:             spiceboxv1alpha1.ModelConfig{Name: "claude-sonnet-5", Provider: "anthropic"},
				ReportSessionCost: true,
			},
			Conditions: []metav1.Condition{{
				Type:               spiceboxv1alpha1.AgentSessionConditionClassResolved,
				Status:             metav1.ConditionTrue,
				Reason:             "AllReferencesResolve",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

// TestWriteOwned_ConditionWrite_DoesNotResendOperatorOwnedFields is the
// regression test for the credential-request ephemeral re-send loop.
//
// Root cause: channelsd's dedup-condition write went through
// agentstatus.WriteOwned's condition path, which did a full Status().Update of
// a reloaded AgentSession. A full Update re-serializes the ENTIRE status,
// including operator-owned effectiveSettings. When channelsd's compiled types
// lag the CRD by a required field (e.g. effectiveSettings.reportSessionCost),
// the Get->Update round-trip silently drops it and the apiserver rejects the
// whole write with "reportSessionCost: Required value" — so the
// CredentialRequestPublished dedup condition never persists and the ephemeral
// re-sends every tick.
//
// The invariant: a writer changing only its owned conditions must issue a
// surgical patch scoped to conditions, never a full-object Update that carries
// (and can be rejected on) fields it does not own.
func TestWriteOwned_ConditionWrite_DoesNotResendOperatorOwnedFields(t *testing.T) {
	sch := writeOwnedScheme(t)
	original := sessionWithEffectiveSettings(t)

	var (
		fullUpdateCalled bool
		conditionPatch   []byte
	)
	c := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
		WithObjects(original).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if sub == "status" {
					fullUpdateCalled = true
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if sub == "status" {
					data, derr := patch.Data(obj)
					require.NoError(t, derr, "compute patch bytes")
					conditionPatch = append([]byte(nil), data...)
				}
				return cl.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	// channelsd adds its approval-owned dedup condition to a copy of the
	// session it read (original), then persists via WriteOwned(OwnerApprovals).
	sess := original.DeepCopy()
	meta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{
		Type:    spiceboxv1alpha1.AgentSessionConditionCredentialRequestPublished,
		Status:  metav1.ConditionTrue,
		Reason:  spiceboxv1alpha1.ReasonCredentialRequestPublished,
		Message: "Delivered credential link prompt covering 1 missing credential(s).",
	})

	require.NoError(t, WriteOwned(context.Background(), c, sess, original, spiceboxv1alpha1.OwnerApprovals),
		"WriteOwned must persist the owned condition")

	// The condition write must NOT be a full-object status Update: a full
	// Update re-serializes operator-owned effectiveSettings and is what makes
	// the write fragile to version skew on a required field.
	assert.False(t, fullUpdateCalled,
		"condition write must be a surgical patch, not a full Status().Update that re-serializes operator-owned fields")

	// It must be a status patch whose body touches only the conditions array —
	// never effectiveSettings (an operator-owned field channelsd must not write).
	require.NotEmpty(t, conditionPatch, "condition write must go out as a status patch")
	assert.NotContains(t, string(conditionPatch), "effectiveSettings",
		"condition patch must not carry operator-owned effectiveSettings")
	assert.Contains(t, string(conditionPatch), "CredentialRequestPublished",
		"condition patch must carry the new condition")

	// And the condition must actually be persisted (dedup guard sticks).
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(original), &got))
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions,
		spiceboxv1alpha1.AgentSessionConditionCredentialRequestPublished),
		"CredentialRequestPublished dedup condition must persist so the ephemeral is not re-sent")
	require.NotNil(t, got.Status.EffectiveSettings, "operator-owned effectiveSettings must be preserved")
	assert.True(t, got.Status.EffectiveSettings.ReportSessionCost,
		"operator-owned effectiveSettings.reportSessionCost must be preserved by a condition write")
}

// A writer that deliberately re-stamps a condition's transition time on a
// reason change with no status change (Admitted False/Reclaimed →
// False/Queued: the session arrives in line now, not at its release) must
// have that time persisted. meta.SetStatusCondition alone keeps the stored
// time whenever the status is unchanged; a writer that did not move the time
// keeps that behaviour.
func TestWriteOwned_CarriesDeliberateTransitionTimeOnSameStatus(t *testing.T) {
	released := metav1.NewTime(time.Now().Add(-48 * time.Hour).Truncate(time.Second))
	queued := metav1.NewTime(time.Now().Truncate(time.Second))
	cases := []struct {
		name    string
		wantLTT metav1.Time
		mutate  func(c *metav1.Condition)
	}{
		{
			name:    "reason changed and transition time moved later: the new time is persisted",
			wantLTT: queued,
			mutate: func(c *metav1.Condition) {
				c.Reason = spiceboxv1alpha1.ReasonAdmissionQueued
				c.LastTransitionTime = queued
			},
		},
		{
			name:    "reason changed, transition time untouched: the stored time is kept",
			wantLTT: released,
			mutate: func(c *metav1.Condition) {
				c.Reason = spiceboxv1alpha1.ReasonAdmissionQueued
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: "default"},
				Status: spiceboxv1alpha1.AgentSessionStatus{Conditions: []metav1.Condition{{
					Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionFalse,
					Reason: spiceboxv1alpha1.ReasonAdmissionReclaimed, LastTransitionTime: released,
				}}},
			}
			c := fake.NewClientBuilder().WithScheme(writeOwnedScheme(t)).
				WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
				WithObjects(original.DeepCopy()).Build()
			var base spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(original), &base))
			sess := base.DeepCopy()
			tc.mutate(&sess.Status.Conditions[0])

			require.NoError(t, WriteOwned(context.Background(), c, sess, &base, spiceboxv1alpha1.OwnerOperator))

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(original), &got))
			cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted)
			require.NotNil(t, cond)
			assert.Equal(t, spiceboxv1alpha1.ReasonAdmissionQueued, cond.Reason)
			assert.True(t, tc.wantLTT.Equal(&cond.LastTransitionTime), "want %v got %v", tc.wantLTT, cond.LastTransitionTime)
		})
	}
}

// TestWriteOwned_EntryAndConditionLandTogether pins the invariant behind a
// resolved approval: the pending entry and the condition that mirrors it are
// one write, so a conflict can delay both but never split them.
//
// They used to be two requests — a resourceVersion-free patch removing the
// entry, then an optimistic-locked patch clearing the condition. When the
// second lost every conflict retry the first had already landed, and the
// session was left with no pending interaction and ToolApprovalPending still
// True. Nothing re-derives that condition, so it stayed that way.
func TestWriteOwned_EntryAndConditionLandTogether(t *testing.T) {
	const cond = spiceboxv1alpha1.AgentSessionConditionToolApprovalPending

	cases := []struct {
		name string
		// conflicts is how many optimistic-locked status patches are refused
		// before one is let through; -1 refuses every one.
		conflicts   int
		wantErr     bool
		wantPending int
		wantCond    metav1.ConditionStatus
	}{
		{
			name:        "no conflict: entry removed and condition False in a single request",
			conflicts:   0,
			wantPending: 0,
			wantCond:    metav1.ConditionFalse,
		},
		{
			name:        "conflicts then success: entry removed and condition False",
			conflicts:   3,
			wantPending: 0,
			wantCond:    metav1.ConditionFalse,
		},
		{
			name:        "every retry conflicts: error, and the entry is still there behind the True condition",
			conflicts:   -1,
			wantErr:     true,
			wantPending: 1,
			wantCond:    metav1.ConditionTrue,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seeded := &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: "default"},
				Status: spiceboxv1alpha1.AgentSessionStatus{
					PendingInteractions: []spiceboxv1alpha1.PendingInteraction{{
						RequestID: "req-1", RequestRef: "req-1", Category: "tool_approval",
						RequestedAt: metav1.Now(),
					}},
					Conditions: []metav1.Condition{{
						Type: cond, Status: metav1.ConditionTrue, Reason: "AwaitingApproval",
						LastTransitionTime: metav1.Now(),
					}},
				},
			}
			remaining := tc.conflicts
			landed := 0
			c := fake.NewClientBuilder().
				WithScheme(writeOwnedScheme(t)).
				WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
				WithObjects(seeded).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						data, derr := patch.Data(obj)
						require.NoError(t, derr, "compute patch bytes")
						// Only an optimistic-locked patch can conflict; a
						// resourceVersion-free one always lands.
						if strings.Contains(string(data), `"resourceVersion"`) && remaining != 0 {
							if remaining > 0 {
								remaining--
							}
							return apierrors.NewConflict(schema.GroupResource{Resource: "agentsessions"}, obj.GetName(),
								errors.New("the object has been modified"))
						}
						landed++
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			var original spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(seeded), &original), "Get before write")
			sess := original.DeepCopy()
			sess.Status.PendingInteractions = nil
			meta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{
				Type: cond, Status: metav1.ConditionFalse, Reason: "AllResolved",
			})

			err := WriteOwned(context.Background(), c, sess, &original, spiceboxv1alpha1.OwnerApprovals)
			if tc.wantErr {
				require.Error(t, err, "WriteOwned must report a write that never landed")
				assert.True(t, apierrors.IsConflict(err), "the conflict must stay recognizable so a caller can redo its read-modify-write")
				assert.Zero(t, landed, "nothing may land when the condition half cannot")
			} else {
				require.NoError(t, err, "WriteOwned")
				assert.Equal(t, 1, landed, "entry and condition must go out as one request")
			}

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(seeded), &got), "Get after write")
			assert.Len(t, got.Status.PendingInteractions, tc.wantPending, "pending entries")
			gotCond := meta.FindStatusCondition(got.Status.Conditions, cond)
			require.NotNil(t, gotCond, "condition present")
			assert.Equal(t, tc.wantCond, gotCond.Status, "condition must agree with the pending entries")
		})
	}
}

// pendingToolApprovalSession is a session with req-1 parked behind a True
// ToolApprovalPending condition — what a caller about to resolve req-1 reads.
func pendingToolApprovalSession() *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: "default"},
		Status: spiceboxv1alpha1.AgentSessionStatus{
			Phase: spiceboxv1alpha1.AgentSessionPhaseRunning,
			PendingInteractions: []spiceboxv1alpha1.PendingInteraction{{
				RequestID: "req-1", RequestRef: "req-1", Category: "tool_approval",
				RequestedAt: metav1.Now(),
			}},
			Conditions: []metav1.Condition{{
				Type: spiceboxv1alpha1.AgentSessionConditionToolApprovalPending, Status: metav1.ConditionTrue,
				Reason: "AwaitingApproval", LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

// parkConcurrently stands in for another writer landing between a caller's read
// and its write: it appends requestID to the stored pending queue.
func parkConcurrently(t *testing.T, c client.Client, key client.ObjectKey, requestID string) {
	t.Helper()
	var cur spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(context.Background(), key, &cur), "Get for concurrent park")
	cur.Status.PendingInteractions = append(cur.Status.PendingInteractions, spiceboxv1alpha1.PendingInteraction{
		RequestID: requestID, RequestRef: requestID, Category: "tool_approval", RequestedAt: metav1.Now(),
	})
	require.NoError(t, c.Status().Update(context.Background(), &cur), "concurrent park")
}

func pendingRequestIDs(sess *spiceboxv1alpha1.AgentSession) []string {
	ids := make([]string, 0, len(sess.Status.PendingInteractions))
	for _, pi := range sess.Status.PendingInteractions {
		ids = append(ids, pi.RequestID)
	}
	return ids
}

// TestWriteOwnedLocked_ConcurrentChangeIsAConflictNotAnOverwrite pins what the
// locked mode is for. A caller resolving req-1 computes "queue empty, condition
// False" from the session it read. If another request is parked before that
// write lands, sending it anyway — under any resourceVersion — drops the new
// request and says nothing is pending while a human is still being asked. The
// locked write must instead be refused, whole, so the caller recomputes.
func TestWriteOwnedLocked_ConcurrentChangeIsAConflictNotAnOverwrite(t *testing.T) {
	const cond = spiceboxv1alpha1.AgentSessionConditionToolApprovalPending
	resolved := func(sess *spiceboxv1alpha1.AgentSession) {
		sess.Status.PendingInteractions = nil
		meta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{Type: cond, Status: metav1.ConditionFalse, Reason: "AllResolved"})
	}

	cases := []struct {
		name string
		// mutate is the change the caller computed from its read.
		mutate func(sess *spiceboxv1alpha1.AgentSession)
	}{
		{
			name:   "queue and condition changed: conflict, the concurrent park and the True condition survive",
			mutate: resolved,
		},
		{
			name: "queue alone changed: conflict, although a non-condition write is resourceVersion-free in the default mode",
			mutate: func(sess *spiceboxv1alpha1.AgentSession) {
				sess.Status.PendingInteractions = nil
			},
		},
		{
			name: "condition alone changed: conflict, with no reload-and-retry inside the helper",
			mutate: func(sess *spiceboxv1alpha1.AgentSession) {
				meta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{Type: cond, Status: metav1.ConditionFalse, Reason: "AllResolved"})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seeded := pendingToolApprovalSession()
			patches := 0
			c := fake.NewClientBuilder().
				WithScheme(writeOwnedScheme(t)).
				WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
				WithObjects(seeded).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patches++
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			key := client.ObjectKeyFromObject(seeded)

			var original spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), key, &original), "caller's read")
			sess := original.DeepCopy()
			tc.mutate(sess)

			parkConcurrently(t, c, key, "req-2")

			err := WriteOwnedLocked(context.Background(), c, sess, &original, spiceboxv1alpha1.OwnerApprovals)
			require.Error(t, err, "a write computed from a superseded read must be refused")
			assert.True(t, apierrors.IsConflict(err), "the refusal must be recognizable as a conflict so the caller redoes its read-modify-write; got %v", err)
			assert.Equal(t, 1, patches, "one attempt, no retry inside the helper")

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), key, &got), "Get after write")
			assert.Equal(t, []string{"req-1", "req-2"}, pendingRequestIDs(&got), "nothing of the refused write may land, and the concurrent park must survive")
			assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, cond), "the condition must stay True while a request is pending")

			// Redone from a fresh read, the same intent — resolve req-1 — lands and
			// keeps what arrived in between.
			var fresh spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(context.Background(), key, &fresh), "fresh read for the redo")
			redo := fresh.DeepCopy()
			redo.Status.PendingInteractions = redo.Status.PendingInteractions[1:]
			require.NoError(t, WriteOwnedLocked(context.Background(), c, redo, &fresh, spiceboxv1alpha1.OwnerApprovals), "redo from a fresh read")
			require.NoError(t, c.Get(context.Background(), key, &got), "Get after redo")
			assert.Equal(t, []string{"req-2"}, pendingRequestIDs(&got), "the redo resolves req-1 and keeps req-2")
		})
	}
}

// TestWriteOwnedLocked_UncontendedAndDegenerateWrites covers the locked mode
// away from a race: it lands in one request, sends nothing when nothing
// changed, and refuses to write unlocked.
func TestWriteOwnedLocked_UncontendedAndDegenerateWrites(t *testing.T) {
	const cond = spiceboxv1alpha1.AgentSessionConditionToolApprovalPending
	newClient := func(t *testing.T, patches *[][]byte) client.Client {
		t.Helper()
		return fake.NewClientBuilder().
			WithScheme(writeOwnedScheme(t)).
			WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
			WithObjects(pendingToolApprovalSession()).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					data, derr := patch.Data(obj)
					require.NoError(t, derr, "compute patch bytes")
					*patches = append(*patches, append([]byte(nil), data...))
					return cl.Status().Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
	}
	key := client.ObjectKey{Namespace: "default", Name: "sess"}

	t.Run("no concurrent writer: entry and condition land in one request locked on the caller's read", func(t *testing.T) {
		var patches [][]byte
		c := newClient(t, &patches)
		var original spiceboxv1alpha1.AgentSession
		require.NoError(t, c.Get(context.Background(), key, &original))
		sess := original.DeepCopy()
		sess.Status.PendingInteractions = nil
		meta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{Type: cond, Status: metav1.ConditionFalse, Reason: "AllResolved"})

		require.NoError(t, WriteOwnedLocked(context.Background(), c, sess, &original, spiceboxv1alpha1.OwnerApprovals))
		require.Len(t, patches, 1, "one request")
		assert.Contains(t, string(patches[0]), `"resourceVersion":"`+original.ResourceVersion+`"`, "locked on the resourceVersion the caller read")
		assert.NotContains(t, string(patches[0]), `"phase"`, "a field the caller did not change is not sent")

		var got spiceboxv1alpha1.AgentSession
		require.NoError(t, c.Get(context.Background(), key, &got))
		assert.Empty(t, got.Status.PendingInteractions, "entry removed")
		assert.False(t, meta.IsStatusConditionTrue(got.Status.Conditions, cond), "condition cleared with it")
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseRunning, got.Status.Phase, "operator-owned phase untouched")
	})

	t.Run("nothing changed: no request is sent", func(t *testing.T) {
		var patches [][]byte
		c := newClient(t, &patches)
		var original spiceboxv1alpha1.AgentSession
		require.NoError(t, c.Get(context.Background(), key, &original))
		require.NoError(t, WriteOwnedLocked(context.Background(), c, original.DeepCopy(), &original, spiceboxv1alpha1.OwnerApprovals))
		assert.Empty(t, patches, "an unchanged session must not be written")
	})

	t.Run("original without a resourceVersion: refused rather than written unlocked", func(t *testing.T) {
		var patches [][]byte
		c := newClient(t, &patches)
		var original spiceboxv1alpha1.AgentSession
		require.NoError(t, c.Get(context.Background(), key, &original))
		original.ResourceVersion = ""
		sess := original.DeepCopy()
		sess.Status.PendingInteractions = nil

		err := WriteOwnedLocked(context.Background(), c, sess, &original, spiceboxv1alpha1.OwnerApprovals)
		require.Error(t, err, "a locked write with nothing to lock on must be refused")
		assert.False(t, apierrors.IsConflict(err), "this is a caller bug, not a conflict to redo")
		assert.Empty(t, patches, "nothing may be sent")
	})
}

// TestWriteOwned_OperatorModeStillLandsThroughAConcurrentWrite pins the default
// mode, the one the operator's callers use, as unchanged by the locked mode: a
// write that changes a scalar and an owned condition together absorbs a
// concurrent writer inside the helper — fresh reload, retry — and lands,
// keeping the other writer's condition. The caller sees no conflict.
func TestWriteOwned_OperatorModeStillLandsThroughAConcurrentWrite(t *testing.T) {
	seeded := pendingToolApprovalSession()
	key := client.ObjectKeyFromObject(seeded)
	collided := false
	patches := 0
	c := fake.NewClientBuilder().
		WithScheme(writeOwnedScheme(t)).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
		WithObjects(seeded).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patches++
				// Another writer lands after the helper's reload and before its
				// first patch, so that patch is refused by the apiserver's own
				// optimistic lock.
				if !collided {
					collided = true
					parkConcurrently(t, cl, key, "req-2")
				}
				return cl.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	var original spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(context.Background(), key, &original), "operator's read")
	sess := original.DeepCopy()
	sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseAwaitingCredentials
	meta.SetStatusCondition(&sess.Status.Conditions, metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionRunnerReady, Status: metav1.ConditionTrue, Reason: "Ready",
	})

	require.NoError(t, WriteOwned(context.Background(), c, sess, &original, spiceboxv1alpha1.OwnerOperator),
		"the default mode retries a conflict itself; the operator's callers see none")
	assert.Equal(t, 2, patches, "refused once, then landed from a fresh reload")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(context.Background(), key, &got))
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingCredentials, got.Status.Phase, "the scalar landed")
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRunnerReady), "the owned condition landed with it")
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionToolApprovalPending), "the other writer's condition is kept")
	assert.Equal(t, []string{"req-1", "req-2"}, pendingRequestIDs(&got), "a queue the operator did not change is not re-sent")
}
