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
//   - status.delegatedUsage: a finished child's actual usage. Added by
//     settleGoalRun in the SAME status write that removes the child's
//     outstanding entry.
//
// So every admitted child is counted as exactly one of outstanding or charged,
// never both and never neither, and the runner's budget check (which counts
// both) holds a child's share against the run from admission on, whether or
// not the run is still waiting on it. Both lists are keyed by request, so
// every write here is idempotent and a crash between two writes repeats work
// rather than doubling or losing it.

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
// the child ran (sr.Status.ChildUsage is set), its actual usage is charged in
// its place. A request that never started a child only releases its
// allotment. Called by resolve before the terminal status write, which also
// carries status.chargedToParent, so a crash between the two re-enters here,
// finds the books already settled, and only sets the marker.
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
	charge := sr.Status.ChildUsage != nil && !run.Status.HasDelegatedCharge(sr.Name)
	held := run.Status.OutstandingFor(sr.Name) != nil
	if charge || held {
		run.Status.OutstandingAllotments = slices.DeleteFunc(run.Status.OutstandingAllotments,
			func(a v1.OutstandingAllotment) bool { return a.Request == sr.Name })
		if charge {
			run.Status.DelegatedUsage = append(run.Status.DelegatedUsage, v1.DelegatedUsageCharge{
				Request: sr.Name,
				Usage:   *sr.Status.ChildUsage.DeepCopy(),
			})
		}
		if err := r.Status().Update(ctx, &run); err != nil {
			return fmt.Errorf("settle the child's usage with goal run %s: %w", key, err)
		}
	}
	if sr.Status.ChildUsage != nil {
		sr.Status.ChargedToParent = true
	}
	return nil
}
