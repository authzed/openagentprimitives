package subagentrequest

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// chargeGoalRun charges a finished child's usage to the goal run that
// delegated it, once. This controller is the only thing that charges a run
// for its children: the runner reads the total back from the run's
// status.delegatedUsage on every budget check and adds nothing of its own. So
// a child is charged whether or not the run was still waiting on it when it
// finished (a delegate call that timed out, a runner that restarted), and a
// child the waiting call did observe is not charged a second time.
//
// Exactly once, across crashes: the run's entry is keyed by the request, so
// writing it again is a no-op, and it is written BEFORE the request records
// status.chargedToParent and resolves in the same status update. A crash
// between the two writes re-enters here on the next reconcile, finds the
// entry, and only sets the marker.
//
// Called with sr.Status.ChildUsage already set. Not a goal run, no usage, or a
// run that no longer exists: nothing to charge, and the marker stays false.
func (r *Reconciler) chargeGoalRun(ctx context.Context, sr *v1.SubagentRequest) error {
	if sr.Status.ChargedToParent || sr.Status.ChildUsage == nil {
		return nil
	}
	key := types.NamespacedName{Namespace: sr.Spec.Parent.Namespace, Name: sr.Spec.Parent.Name}
	var run v1.AgentSession
	if err := r.reader().Get(ctx, key, &run); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("subagentrequest: the delegating session is gone; its child's usage is not charged",
				"request", sr.Namespace+"/"+sr.Name, "parent", key.String())
			return nil
		}
		return fmt.Errorf("read the delegating session to charge its child's usage: %w", err)
	}
	if run.Spec.GoalExecution == nil {
		return nil
	}
	if !run.Status.HasDelegatedCharge(sr.Name) {
		run.Status.DelegatedUsage = append(run.Status.DelegatedUsage, v1.DelegatedUsageCharge{
			Request: sr.Name,
			Usage:   *sr.Status.ChildUsage.DeepCopy(),
		})
		// An Update of the status just read past the cache: its
		// resourceVersion makes it optimistic, so a concurrent writer's
		// change is never overwritten; a conflict requeues, re-reads and
		// tries again.
		if err := r.Status().Update(ctx, &run); err != nil {
			return fmt.Errorf("charge the child's usage to goal run %s: %w", key, err)
		}
	}
	sr.Status.ChargedToParent = true
	return nil
}
