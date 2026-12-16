package pipeline

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// collideOnFirstStatusPatch wraps inner so that the FIRST status patch sent
// through the returned client is preceded by during — another writer landing
// between the caller's read and its write. The patch itself is then delivered
// unchanged, so whether it conflicts is the fake apiserver's own
// resourceVersion check, not something this helper decides.
func collideOnFirstStatusPatch(t *testing.T, inner client.Client, during func(inner client.Client)) client.Client {
	t.Helper()
	var collided atomic.Bool
	return interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if collided.CompareAndSwap(false, true) {
				during(c)
			}
			return c.Status().Patch(ctx, obj, patch, opts...)
		},
	})
}

// conflictStatusPatches wraps inner so that the first n status patches (every
// one when n < 0) are refused with a conflict, and counts the attempts.
func conflictStatusPatches(t *testing.T, inner client.Client, n int, onConflict func()) (client.Client, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	return interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if seen := int(attempts.Add(1)); n < 0 || seen <= n {
				if onConflict != nil {
					onConflict()
				}
				return apierrors.NewConflict(schema.GroupResource{Resource: "agentsessions"}, obj.GetName(),
					errors.New("the object has been modified"))
			}
			return c.Status().Patch(ctx, obj, patch, opts...)
		},
	}), &attempts
}

// withFastApprovalStatusBackoff keeps the redo's attempt count but shrinks its
// sleeps, for tests that exhaust it. It swaps a package variable, so a test
// using it must not run in parallel.
func withFastApprovalStatusBackoff(t *testing.T) {
	t.Helper()
	saved := approvalStatusBackoff
	approvalStatusBackoff = wait.Backoff{Steps: saved.Steps, Duration: time.Millisecond, Factor: 1}
	t.Cleanup(func() { approvalStatusBackoff = saved })
}

// TestUpdateApprovalStatus_RedoesFromAFreshReadUntilItLandsOrGivesUp pins the
// contract every approval writer in this package leans on: the mutation is
// recomputed against a new read on each conflict, the work is bounded, and
// giving up is an error the caller can see.
func TestUpdateApprovalStatus_RedoesFromAFreshReadUntilItLandsOrGivesUp(t *testing.T) {
	withFastApprovalStatusBackoff(t)
	steps := approvalStatusBackoff.Steps
	key := sessKeyForFixture()
	park := func(id string) func(sess *spiceboxv1alpha1.AgentSession) error {
		return func(sess *spiceboxv1alpha1.AgentSession) error {
			sess.Status.PendingInteractions = append(sess.Status.PendingInteractions, spiceboxv1alpha1.PendingInteraction{
				RequestID: id, RequestRef: id, Category: "content_inspection", RequestedAt: metav1.Now(),
			})
			return nil
		}
	}

	cases := []struct {
		name string
		// conflicts is how many status patches are refused first; -1 refuses all.
		conflicts    int
		mutate       func(sess *spiceboxv1alpha1.AgentSession) error
		wantErr      func(t *testing.T, err error)
		wantMutates  int
		wantPatches  int
		wantPending  int
		wantReturned bool
	}{
		{
			name:         "no conflict: one read, one write",
			mutate:       park("req-1"),
			wantMutates:  1,
			wantPatches:  1,
			wantPending:  1,
			wantReturned: true,
		},
		{
			name:         "conflicts on every attempt but the last: the mutation is redone each time and lands once",
			conflicts:    steps - 1,
			mutate:       park("req-1"),
			wantMutates:  steps,
			wantPatches:  steps,
			wantPending:  1,
			wantReturned: true,
		},
		{
			name:      "every attempt conflicts: gives up after the bounded number of attempts with the conflict, nothing written",
			conflicts: -1,
			mutate:    park("req-1"),
			wantErr: func(t *testing.T, err error) {
				assert.True(t, apierrors.IsConflict(err), "the caller must be able to tell why nothing landed; got %v", err)
			},
			wantMutates: steps,
			wantPatches: steps,
		},
		{
			name:         "the mutation changes nothing: no write is sent",
			mutate:       func(*spiceboxv1alpha1.AgentSession) error { return nil },
			wantMutates:  1,
			wantReturned: true,
		},
		{
			name:   "the mutation fails: its error is returned, without a write and without a redo",
			mutate: func(*spiceboxv1alpha1.AgentSession) error { return errors.New("cannot sign") },
			wantErr: func(t *testing.T, err error) {
				assert.ErrorContains(t, err, "cannot sign")
			},
			wantMutates: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newFakeK8sClientWithExistingSession(t, "U_ALICE")
			cli, patches := conflictStatusPatches(t, inner, tc.conflicts, nil)
			mutates := 0
			written, err := updateApprovalStatus(context.Background(), cli, key, func(sess *spiceboxv1alpha1.AgentSession) error {
				mutates++
				assert.Empty(t, sess.Status.PendingInteractions, "each attempt must start from the stored session, not from the previous attempt's copy")
				return tc.mutate(sess)
			})
			if tc.wantErr != nil {
				require.Error(t, err)
				tc.wantErr(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantReturned, written != nil, "the persisted copy is returned exactly when the update succeeded")
			assert.Equal(t, tc.wantMutates, mutates, "mutation runs")
			assert.Equal(t, tc.wantPatches, int(patches.Load()), "status patches sent")

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, inner.Get(context.Background(), key, &got))
			assert.Len(t, got.Status.PendingInteractions, tc.wantPending, "stored pending entries")
		})
	}
}

// TestUpdateApprovalStatus_StopsWaitingWhenTheContextEnds: the sleeps between
// attempts observe ctx. With the production backoff a write that keeps
// conflicting would otherwise sit out more than a second of sleeps after its
// caller had gone.
func TestUpdateApprovalStatus_StopsWaitingWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	// Cancelled from inside the first refused write, i.e. just before the first
	// backoff sleep would begin.
	cli, patches := conflictStatusPatches(t, inner, -1, cancel)

	start := time.Now()
	_, err := updateApprovalStatus(ctx, cli, sessKeyForFixture(), func(sess *spiceboxv1alpha1.AgentSession) error {
		sess.Status.PendingInteractions = append(sess.Status.PendingInteractions, spiceboxv1alpha1.PendingInteraction{
			RequestID: "req-1", RequestRef: "req-1", Category: "content_inspection", RequestedAt: metav1.Now(),
		})
		return nil
	})
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.Canceled, "the context's error is what the caller gets")
	assert.ErrorContains(t, err, "modified", "and it still says the write had been conflicting")
	assert.Equal(t, 1, int(patches.Load()), "no attempt is made after the context ends")
	// Ignoring ctx would cost every sleep of the production backoff: over 1.5s.
	assert.Less(t, elapsed, time.Second, "it must return without sitting out the backoff")
}
