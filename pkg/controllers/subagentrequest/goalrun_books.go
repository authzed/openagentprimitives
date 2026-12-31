package subagentrequest

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// A goal run's books for its children live on the run's own status, and this
// controller is the only thing that writes them (the AgentSession webhook
// keeps the run's runner out of both lists):
//
//   - status.outstandingAllotments: a child admitted and not yet charged, with
//     the budget it was allotted. Added by holdAllotment before the child is
//     created.
//   - status.delegatedUsage: a finished child's actual usage, or, for a child
//     that ran but vanished before its usage was read, its whole allotment.
//     Added by settleGoalRun in the SAME status write that removes the
//     child's outstanding entry.
//
// So every admitted child is counted as exactly one of outstanding or charged,
// never both and never neither, and the runner's budget check (which counts
// both) holds a child's share against the run from admission on, whether or
// not the run is still waiting on it. Both lists are keyed by request name, so
// every write here is idempotent and a crash between two writes repeats work
// rather than doubling or losing it. A name is never reused against the same
// run: admission refuses a request whose name already has a charge
// (GoalRunRequestNameReused), which would otherwise find that earlier charge
// here and never be charged itself.

// holdAllotment records b as the allotment of sr's child in the run's
// status.outstandingAllotments, before the child is created. A retry of the
// same admission finds the entry already there and writes nothing.
//
// If the delegation then fails before resolving, the entry stays until
// settleGoalRun removes it when the request resolves; if the request is
// deleted unresolved, the entry stays and keeps counting against the run,
// which over-counts and never over-spends.
func (r *Reconciler) holdAllotment(ctx context.Context, sr *v1.SubagentRequest, run *v1.AgentSession, b v1.BudgetConfig) error {
	if run.Status.OutstandingFor(sr.Name) != nil {
		return nil
	}
	run.Status.OutstandingAllotments = append(run.Status.OutstandingAllotments, v1.OutstandingAllotment{Request: sr.Name, Budget: b})
	// An Update of the status just read past the cache: its resourceVersion
	// makes it optimistic, so a concurrent writer's change is never
	// overwritten; a conflict requeues, re-reads and tries again.
	if err := r.Status().Update(ctx, run); err != nil {
		return fmt.Errorf("hold the child's allotment against goal run %s/%s: %w", run.Namespace, run.Name, err)
	}
	return nil
}

// settleGoalRun closes a resolving request's entry in its goal run's books,
// in one status write: the child's outstanding allotment is removed and, when
// the child ran, a charge is added in its place. The charge is the child's
// actual usage (sr.Status.ChildUsage) when it was read; when the child was
// created (sr.Status.ChildRef) but vanished before it could be, the charge is
// the whole allotment, the most it could have spent. A request that never
// started a child only releases its allotment. Called by resolve before the
// terminal status write, which also carries status.chargedToParent, so a
// crash between the two re-enters here, finds the books already settled, and
// only sets the marker.
//
// Not a goal run, or a run that no longer exists: nothing to settle.
func (r *Reconciler) settleGoalRun(ctx context.Context, sr *v1.SubagentRequest) error {
	if sr.Status.ChargedToParent {
		return nil
	}
	key := types.NamespacedName{Namespace: sr.Spec.Parent.Namespace, Name: sr.Spec.Parent.Name}
	var run v1.AgentSession
	if err := r.reader().Get(ctx, key, &run); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("subagentrequest: the delegating session is gone; nothing to settle for its child",
				"request", sr.Namespace+"/"+sr.Name, "parent", key.String())
			return nil
		}
		return fmt.Errorf("read the delegating session to settle its child's usage: %w", err)
	}
	if run.Spec.GoalExecution == nil {
		return nil
	}
	held := run.Status.OutstandingFor(sr.Name)
	usage := sr.Status.ChildUsage
	if usage == nil && sr.Status.ChildRef != nil {
		usage = vanishedChildCharge(held, sr.Status.AllottedBudget)
	}
	charge := usage != nil && !run.Status.HasDelegatedCharge(sr.Name)
	if charge || held != nil {
		run.Status.OutstandingAllotments = slices.DeleteFunc(run.Status.OutstandingAllotments,
			func(a v1.OutstandingAllotment) bool { return a.Request == sr.Name })
		if charge {
			run.Status.DelegatedUsage = append(run.Status.DelegatedUsage, v1.DelegatedUsageCharge{
				Request: sr.Name,
				Usage:   *usage.DeepCopy(),
			})
		}
		if err := r.Status().Update(ctx, &run); err != nil {
			return fmt.Errorf("settle the child's usage with goal run %s: %w", key, err)
		}
	}
	// Marked once the run holds this child's charge, whichever pass wrote it.
	// Only a request that created a child can own a charge: admission refuses
	// one whose name already has a charge, so for a request without a child
	// an entry under its name is not its own.
	if sr.Status.ChildRef != nil && run.Status.HasDelegatedCharge(sr.Name) {
		sr.Status.ChargedToParent = true
	}
	return nil
}

// vanishedChildCharge is what a child that was created but vanished before
// its usage was read is charged: everything it was allotted, the most its own
// budget let it spend, counted as the runner counts an outstanding allotment
// (tokens as input). Releasing the allotment instead would drop whatever the
// child did spend from the run's books. The held entry is preferred;
// allottedBudget covers a request admitted before the run kept these books.
// Nil when neither is known, and then nothing is charged.
func vanishedChildCharge(held, allottedBudget *v1.BudgetConfig) *v1.AgentSessionProgress {
	b := held
	if b == nil {
		b = allottedBudget
	}
	if b == nil {
		return nil
	}
	return &v1.AgentSessionProgress{TurnCount: b.MaxTurns, InputTokens: b.MaxTokens}
}
