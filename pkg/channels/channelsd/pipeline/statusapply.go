package pipeline

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentstatus"
)

// applyApprovalStatus persists the channelsd-owned approval surface changes
// (pending queues + *ApprovalPending conditions + interact-permission snapshot)
// in ONE write locked on the resourceVersion of original — the session as this
// caller read it (agentstatus.WriteOwnedLocked). Only the fields that changed
// between original and sess (the mutated copy) are sent, so the operator's
// concurrent writes are never reverted; and because the write is locked on the
// caller's own read, a queue another writer changed in the meantime is never
// overwritten with this caller's stale copy of it — the write comes back as a
// conflict instead, with nothing persisted.
//
// It makes a single attempt. Production code goes through updateApprovalStatus,
// which redoes the read-modify-write on that conflict.
func applyApprovalStatus(ctx context.Context, c client.Client, sess, original *spiceboxv1alpha1.AgentSession) error {
	return agentstatus.WriteOwnedLocked(ctx, c, sess, original, spiceboxv1alpha1.OwnerApprovals)
}

// approvalStatusBackoff bounds how long an approval-status write keeps redoing
// itself after a write conflict. Worst case: six attempts, each one Get and one
// Patch (12 API round trips), separated by five sleeps of 50ms doubling to
// 800ms — 1.55s, at most ~1.7s with jitter — plus the round trips themselves.
//
// It is deliberately patient. Nothing re-delivers a resolution or a park, so a
// write that gives up leaves the session showing a decision as pending that
// nobody can make any more, or a prompt that was never raised — and these
// writes land exactly when the runner and the operator are busiest writing the
// same object.
var approvalStatusBackoff = wait.Backoff{Steps: 6, Duration: 50 * time.Millisecond, Factor: 2, Jitter: 0.1}

// updateApprovalStatus is how channelsd changes the approval surface of an
// AgentSession: read the session fresh, let mutate change a copy of it, and
// persist the difference with applyApprovalStatus — redoing the WHOLE
// read-modify-write from a new read when the write conflicts, in the style of
// retry.RetryOnConflict but bounded by approvalStatusBackoff and by ctx.
//
// mutate therefore runs once per attempt, each time against the session as it
// is NOW, and must derive everything it writes from that argument: re-find the
// entry by its request ref, recount the queue, recompute the condition. It must
// not capture a session read earlier, and must be safe to run more than once —
// side effects (a SpiceDB write, a publish) belong outside it. A mutate that
// changes nothing writes nothing. An error from mutate aborts without a write.
//
// It returns the copy that was persisted (or left unchanged). When every
// attempt conflicts the last conflict is returned (apierrors.IsConflict); when
// ctx ends first — the sleeps between attempts observe it — the context's error
// is. Both are logged here with the session; the logger in ctx carries whatever
// the caller added (the request ref).
func updateApprovalStatus(ctx context.Context, c client.Client, key client.ObjectKey, mutate func(sess *spiceboxv1alpha1.AgentSession) error) (*spiceboxv1alpha1.AgentSession, error) {
	var (
		written  *spiceboxv1alpha1.AgentSession
		conflict error
		attempts int
	)
	err := wait.ExponentialBackoffWithContext(ctx, approvalStatusBackoff, func(ctx context.Context) (bool, error) {
		attempts++
		var sess spiceboxv1alpha1.AgentSession
		if err := c.Get(ctx, key, &sess); err != nil {
			return false, fmt.Errorf("get session %s: %w", key, err)
		}
		cp := sess.DeepCopy()
		if err := mutate(cp); err != nil {
			return false, err
		}
		switch err := applyApprovalStatus(ctx, c, cp, &sess); {
		case err == nil:
			written = cp
			return true, nil
		case apierrors.IsConflict(err):
			conflict = err
			return false, nil
		default:
			return false, err
		}
	})
	if err == nil {
		return written, nil
	}
	if wait.Interrupted(err) {
		// Out of attempts, or ctx ended. Hand back the conflict itself when that
		// is all that went wrong, so the caller sees why nothing landed.
		if ctx.Err() == nil && conflict != nil {
			err = conflict
		} else if conflict != nil {
			err = fmt.Errorf("%w (last attempt: %v)", err, conflict)
		}
		log.FromContext(ctx).Info("approval status write gave up; nothing was persisted",
			"session", key.String(), "attempts", attempts, "err", err.Error())
	}
	return nil, err
}
