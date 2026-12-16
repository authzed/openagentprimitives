package agentsession

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// predecessorCleanupPoll is how often a session re-checks for an object a
// deleted session of the same name still holds. Garbage collection normally
// takes a few seconds; a runner pod may use its whole termination grace period.
const predecessorCleanupPoll = time.Second

// ownedByOtherSession reports whether obj belongs to an AgentSession other than
// sess. A session's Secret and runner Pod are named after the session, and the
// garbage collector removes them only after the session object itself is gone,
// so one created under a just-deleted session's name can find them still there.
// Using them would hand the new session the old one's memory token and audit
// signing key, or take the old one's terminating pod for its own runner, and
// the collector would then delete them from under it.
func ownedByOtherSession(obj metav1.Object, sess *spiceboxv1alpha1.AgentSession) bool {
	owner := metav1.GetControllerOf(obj)
	return owner != nil && owner.Kind == "AgentSession" && owner.UID != sess.UID
}

// waitForPredecessorCleanup requeues until the named object is gone.
func (r *Reconciler) waitForPredecessorCleanup(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, kind, name string) (ctrl.Result, error) {
	log.FromContext(ctx).Info("a deleted session of the same name still owns an object this session needs; waiting for it to be garbage collected",
		"session", sess.Namespace+"/"+sess.Name, "kind", kind, "object", name)
	return ctrl.Result{RequeueAfter: predecessorCleanupPoll}, nil
}
