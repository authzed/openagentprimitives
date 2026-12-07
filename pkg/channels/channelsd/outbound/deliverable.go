// The Channel Deliverable condition: the relay's record of whether the most
// recent real delivery attempt through a Channel landed. Connected (owned by
// the listener manager) answers "does the socket attach"; this answers "does
// a send actually arrive" — the two diverge exactly in the incident this
// exists for, a Slack bot whose token is healthy but who was never invited to
// (or was evicted from) the destination channel, where every agent reply dies
// as a channelsd log line while the Channel looks green everywhere.
// pkg/controllers/monitoring watches the condition, so the first failed
// delivery reaches the monitoring channel instead of only the logs.
package outbound

import (
	"context"
	"fmt"

	"golang.org/x/sync/semaphore"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

// maxDeliveryErrorRunes bounds the condition message. Provider errors are
// short ("not_in_channel"); the cap only defends against a pathological error
// that embeds a payload, so the status object stays readable.
const maxDeliveryErrorRunes = 512

// deliverableOutcome is one delivery attempt's result, in exactly the
// granularity the condition stores: success, or failure plus the error text.
// Comparing outcomes (not just the boolean) means a failure whose error
// CHANGES still rewrites the message — the operator fixing error A deserves
// to see error B — while an unchanged outcome writes nothing.
type deliverableOutcome struct {
	ok      bool
	message string
}

// noteDeliveryOutcome folds one Send result into the Channel's Deliverable
// condition, writing status only when the outcome differs from what is
// already recorded. A broken channel receives every envelope its sessions
// emit, so this must not cost one status write per failed send: the
// per-channel memo short-circuits repeats, and on a memo miss (process start)
// the live condition is compared first so a restart against an unchanged
// outcome writes nothing. The memo is populated only after a successful
// write, so a failed patch is retried on the next outcome rather than
// silently believed. Map growth is bounded by the set of Channel CRs actually
// routed through, which is operator-created and small.
//
// Failure to record is logged and dropped, never allowed to affect the
// delivery path itself: the condition is an observation about sends, and an
// apiserver hiccup while recording one must not break or retry the send.
func (r *Relay) noteDeliveryOutcome(ctx context.Context, ns string, binding *spiceboxv1alpha1.ChannelBinding, sendErr error) {
	if !r.RecordDeliverability || binding == nil || binding.Name == "" {
		return
	}
	desired := deliverableOutcome{ok: sendErr == nil}
	if sendErr != nil {
		msg := sendErr.Error()
		if runes := []rune(msg); len(runes) > maxDeliveryErrorRunes {
			msg = string(runes[:maxDeliveryErrorRunes]) + "…"
		}
		desired.message = msg
	}
	key := ns + "/" + binding.Name

	// The common case — the outcome already recorded — answers from the memo
	// without queueing behind another session's write. Skipping here cannot
	// leave the memo disagreeing with the live condition (the property the
	// lock below exists for), because a skipped outcome writes neither. What
	// it gives up is ordering between outcomes that overlap: a success that
	// arrives while a failure is still being written is not recorded after
	// it, and the condition reads False until the Channel's next success.
	// Overlapping outcomes have no order worth preserving, and the lock never
	// gave them one either — it recorded whichever happened to acquire last.
	if r.deliveryOutcomeRecorded(key, desired) {
		return
	}

	logger := log.FromContext(ctx)
	// One WRITE per Channel at a time, held across the read, the patch and
	// the memo write — deliberately across that I/O. Sessions sharing a
	// Channel are relayed concurrently, and with only the memo locked a
	// failure and a success could each patch and then record in opposite
	// orders, leaving the memo disagreeing with the live condition, which
	// then suppresses every later write that would fix it. Waiting is bounded
	// by ctx, so a waiter cannot outlive its own delivery's budget.
	unlock, err := r.lockDeliveryChannel(ctx, key)
	if err != nil {
		logger.Info("outbound relay: Deliverable condition not recorded; another write for the Channel was still in flight",
			"channel", key, "err", err.Error())
		return
	}
	defer unlock()

	// Re-read under the lock: the write this one waited on may have recorded
	// exactly this outcome.
	r.delivMu.Lock()
	prev, known := r.delivOutcomes[key]
	r.delivMu.Unlock()
	if known && prev == desired {
		return
	}

	// The Channel may come from a cache (channelsd's relay client serves it
	// from an informer), and a merge patch replaces status.conditions whole —
	// so a patch computed from a copy that predates another writer's condition
	// would erase that condition. The optimistic lock makes the API server
	// refuse such a patch instead, and the retry re-reads: a conflict is what
	// tells the relay client its cached copy is stale, so the second read is
	// served live.
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var live spiceboxv1alpha1.Channel
		if err := r.K8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: binding.Name}, &live); err != nil {
			return fmt.Errorf("read Channel: %w", err)
		}
		if !known {
			if cur := conditions.Find(live.Status.Conditions, spiceboxv1alpha1.ChannelConditionDeliverable); cur != nil &&
				(deliverableOutcome{ok: cur.Status == metav1.ConditionTrue, message: cur.Message}) == desired {
				return nil
			}
		}
		updated := live.DeepCopy()
		if desired.ok {
			conditions.SetTrue(updated, &updated.Status.Conditions,
				spiceboxv1alpha1.ChannelConditionDeliverable, spiceboxv1alpha1.ReasonChannelDeliverySucceeded)
		} else {
			conditions.SetFalse(updated, &updated.Status.Conditions,
				spiceboxv1alpha1.ChannelConditionDeliverable, spiceboxv1alpha1.ReasonChannelDeliveryFailed, desired.message)
		}
		return r.K8s.Status().Patch(ctx, updated, client.MergeFromWithOptions(&live, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		logger.Info("outbound relay: Deliverable condition not recorded",
			"channel", key, "err", err.Error())
		return
	}
	r.rememberDeliveryOutcome(key, desired)
}

func (r *Relay) rememberDeliveryOutcome(key string, o deliverableOutcome) {
	r.delivMu.Lock()
	defer r.delivMu.Unlock()
	if r.delivOutcomes == nil {
		r.delivOutcomes = make(map[string]deliverableOutcome)
	}
	r.delivOutcomes[key] = o
}

// deliveryOutcomeRecorded reports whether o is the outcome already recorded
// for the Channel, from the memo alone.
func (r *Relay) deliveryOutcomeRecorded(key string, o deliverableOutcome) bool {
	r.delivMu.Lock()
	defer r.delivMu.Unlock()
	prev, known := r.delivOutcomes[key]
	return known && prev == o
}

// lockDeliveryChannel serializes noteDeliveryOutcome's writes per Channel key,
// giving up with ctx's error if ctx ends first. A weighted semaphore of one
// rather than a sync.Mutex so that waiting can be abandoned. The lock map is
// bounded like delivOutcomes, by the Channels actually routed through.
func (r *Relay) lockDeliveryChannel(ctx context.Context, key string) (unlock func(), err error) {
	r.delivMu.Lock()
	if r.delivLocks == nil {
		r.delivLocks = make(map[string]*semaphore.Weighted)
	}
	l, ok := r.delivLocks[key]
	if !ok {
		l = semaphore.NewWeighted(1)
		r.delivLocks[key] = l
	}
	r.delivMu.Unlock()
	if err := l.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { l.Release(1) }, nil
}
