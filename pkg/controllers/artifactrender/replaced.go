package artifactrender

import (
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
)

// defaultReplacedWidgetGrace keeps a replaced widget long enough for a page
// that read the session just before the replacement to finish loading it.
const defaultReplacedWidgetGrace = 5 * time.Minute

// deleteIfReplaced deletes a finished widget render once its session shows a
// different widget under the same key. Without it, a dashboard refreshed daily
// keeps every past page in the artifact store until its session is deleted. The
// runner that replaces a widget holds no delete on renders, so it only records
// the replacement and the operator acts on it here. Deleting the CR is enough:
// finalize removes the stored bytes.
//
// The session's status.activeWidgets is the only evidence used, and it must
// positively name ANOTHER artifact under this render's key. A render missing
// from the list for any other reason (dropped by the cap, never recorded) is
// kept.
//
// The grace runs from the later of two times:
//
//   - the replacement being recorded, so an open page has time to switch;
//   - this render's own creation, because the runner creates a render BEFORE
//     recording it. In that window the session still names the previous widget,
//     and the newest render would otherwise be the one that looks replaced.
//
// The session remembers only its LATEST replacement, so the first one seen is
// kept on the render as a Replaced condition. Reading the session's time on
// every pass would restart the grace at each refresh, and a dashboard refreshed
// more often than the grace would keep every page it ever showed.
//
// A stale read of the session is safe: it can only show an older list, which
// either still names this render or names nothing newer than is true.
//
// Both the key label and the list are written by the session's runner, so what
// they can cause is bounded to that session: the session is found through the
// render's sole AgentSession owner and must match it by UID.
func (r *Reconciler) deleteIfReplaced(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender) (ctrl.Result, error) {
	key := cr.Labels[artifacts.LabelWidgetKey]
	artifactID := cr.Labels[artifacts.LabelArtifactID]
	if key == "" || artifactID == "" {
		return ctrl.Result{}, nil
	}
	owner, ok := spiceboxv1alpha1.SoleAgentSessionOwner(cr.OwnerReferences)
	if !ok {
		return ctrl.Result{}, nil
	}
	var sess spiceboxv1alpha1.AgentSession
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: cr.Namespace, Name: owner.Name}, &sess); err != nil {
		// A session that is gone takes its renders with it.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if sess.UID != owner.UID {
		return ctrl.Result{}, nil
	}
	i := slices.IndexFunc(sess.Status.ActiveWidgets, func(w spiceboxv1alpha1.WidgetRef) bool { return w.Key == key })
	if i < 0 || sess.Status.ActiveWidgets[i].ArtifactID == artifactID {
		return ctrl.Result{}, nil
	}
	current := sess.Status.ActiveWidgets[i]

	since, record := cr.CreationTimestamp.Time, false
	if c := conditions.Find(cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionReplaced); c != nil {
		since = c.LastTransitionTime.Time
	} else if at := current.RecordedAt; at != nil && !at.Time.Before(since) {
		// One recorded before this render existed did not replace it.
		since, record = at.Time, true
	}
	if wait := time.Until(since.Add(r.replacedWidgetGrace())); wait > 0 {
		if record {
			conditions.Set(cr, &cr.Status.Conditions, metav1.Condition{
				Type: spiceboxv1alpha1.ArtifactRenderConditionReplaced, Status: metav1.ConditionTrue,
				Reason: spiceboxv1alpha1.ReasonArtifactRenderWidgetReplaced, LastTransitionTime: metav1.NewTime(since),
				Message: "the session shows a later widget in this one's place",
			})
			if err := r.Client.Status().Update(ctx, cr); err != nil {
				return ctrl.Result{}, fmt.Errorf("record when a widget render was replaced: %w", err)
			}
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if err := r.Client.Delete(ctx, cr, client.Preconditions{UID: &cr.UID}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("delete replaced widget render: %w", err)
	}
	log.FromContext(ctx).Info("artifactrender: deleted a widget render its session has replaced",
		"namespace", cr.Namespace, "name", cr.Name, "session", owner.Name,
		"artifactID", artifactID, "replacedBy", current.ArtifactID)
	return ctrl.Result{}, nil
}

func (r *Reconciler) replacedWidgetGrace() time.Duration {
	if r.ReplacedWidgetGrace <= 0 {
		return defaultReplacedWidgetGrace
	}
	return r.ReplacedWidgetGrace
}

// activeWidgetsChanged passes only session updates that changed which widgets
// are shown. Sessions are written constantly, and nothing else about them
// matters here. Creates are skipped: at startup every render is reconciled
// anyway, which covers a replacement recorded while the operator was down.
var activeWidgetsChanged = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*spiceboxv1alpha1.AgentSession)
		after, ok2 := e.ObjectNew.(*spiceboxv1alpha1.AgentSession)
		return ok1 && ok2 && !equality.Semantic.DeepEqual(before.Status.ActiveWidgets, after.Status.ActiveWidgets)
	},
}

// keyedRendersOf maps a session to its renders that a later widget could have
// replaced.
func (r *Reconciler) keyedRendersOf(ctx context.Context, sess client.Object) []reconcile.Request {
	var renders spiceboxv1alpha1.ArtifactRenderList
	if err := r.Client.List(ctx, &renders, client.InNamespace(sess.GetNamespace()),
		client.HasLabels{artifacts.LabelWidgetKey}); err != nil {
		log.FromContext(ctx).Info("artifactrender: listing a session's widget renders failed; replaced ones stay until its next widget change",
			"namespace", sess.GetNamespace(), "session", sess.GetName(), "err", err.Error())
		return nil
	}
	var out []reconcile.Request
	for i := range renders.Items {
		if owner, ok := spiceboxv1alpha1.SoleAgentSessionOwner(renders.Items[i].OwnerReferences); ok && owner.UID == sess.GetUID() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&renders.Items[i])})
		}
	}
	return out
}
