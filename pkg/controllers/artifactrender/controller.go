// Package artifactrender hosts the ArtifactRender CRD reconciler. It
// drives the phase machine Pending → Rendering → Ready/Failed by
// dispatching to the registered renderer plug-in (pkg/channels/channelassets/registry)
// and persisting rendered bytes to the operator's artifactstore.
//
// v1 supports only InProcess renderers. PodSpawn renderers fail fast
// with FailureReason=RendererUnknown for forward compatibility — the
// CRD shape doesn't change when PodSpawn lands.
package artifactrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets/registry"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
	apreconcile "github.com/authzed/openagentprimitives/pkg/controllers/internal/reconcile"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

// toCRWarnings maps the renderer's structured warnings onto the CRD status
// mirror type (the apis package can't import channelassets).
func toCRWarnings(ws []channelassets.Warning) []spiceboxv1alpha1.SanitizerWarning {
	if len(ws) == 0 {
		return nil
	}
	out := make([]spiceboxv1alpha1.SanitizerWarning, 0, len(ws))
	for _, w := range ws {
		out = append(out, spiceboxv1alpha1.SanitizerWarning{
			Kind: w.Kind, Name: w.Name, Action: w.Action, Count: w.Count, Note: w.Note,
		})
	}
	return out
}

// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=artifactrenders,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=artifactrenders/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=artifactrenders/finalizers,verbs=update
// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=agentsessions,verbs=get;list;watch

// ownerNotFoundGrace bounds how long a render keeps retrying when its owning
// AgentSession is not found. A render is created by (or for) a live session,
// so NotFound right after creation is a read racing that session's creation,
// not a verdict; past this age since the render's creation, NotFound is final
// and the render fails with PayloadRefOutOfScope.
const ownerNotFoundGrace = 30 * time.Second

// ownerNotFoundRetry is the requeue interval inside ownerNotFoundGrace.
const ownerNotFoundRetry = 2 * time.Second

// errOwnerSessionNotFound marks a verdict whose only fault is that the owning
// AgentSession does not exist (yet, or any more).
var errOwnerSessionNotFound = errors.New("owning AgentSession not found")

// Reconciler implements the ArtifactRender controller.
type Reconciler struct {
	Client client.Client
	Store  artifactstore.Store

	// APIReader reads the owning AgentSession when spec.payloadRef is
	// verified. The operator passes its uncached API reader, as the admission
	// webhook does: a stale cache could vouch for a deleted session's UID, or
	// miss a session created moments ago. nil falls back to Client, for
	// unit tests over a fake client.
	APIReader client.Reader

	// MaxOutputAbsolute caps both input and output byte size in addition
	// to per-renderer caps. <=0 falls back to channelassets.MaxArtifactBytes.
	MaxOutputAbsolute int64

	// ReplacedWidgetGrace is how long a replaced widget's render is kept; see
	// deleteIfReplaced. <=0 falls back to defaultReplacedWidgetGrace.
	ReplacedWidgetGrace time.Duration
}

// Reconcile drives the phase machine for a single ArtifactRender.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr spiceboxv1alpha1.ArtifactRender
	if cont, err := apreconcile.LoadInto(ctx, r.Client, req.NamespacedName, &cr); !cont {
		return ctrl.Result{}, err
	}

	if !cr.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &cr)
	}

	if added, err := apreconcile.EnsureFinalizer(ctx, r.Client, &cr, spiceboxv1alpha1.FinalizerArtifactRender); added || err != nil {
		return ctrl.Result{Requeue: added}, err
	}

	if cr.Status.Phase == spiceboxv1alpha1.ArtifactRenderPhaseReady ||
		cr.Status.Phase == spiceboxv1alpha1.ArtifactRenderPhaseFailed {
		if res, err := r.backfillPayloadRefScope(ctx, &cr); err != nil || !res.IsZero() {
			return res, err
		}
		return r.deleteIfReplaced(ctx, &cr)
	}

	return r.runRender(ctx, &cr)
}

// runRender resolves the renderer, reads the payload, dispatches with a
// deadline, and persists the outcome in a SINGLE Status().Update call.
//
// The Pending → Rendering → Ready/Failed transitions are tracked
// in-memory only; we don't push an interim Rendering status to the API
// server. Reasons:
//
//   - InProcess renderers complete in milliseconds, so the Rendering
//     state is barely visible to consumers anyway.
//   - A two-phase status update sequence (Rendering, then Ready/Failed)
//     bumps ResourceVersion between calls and risks an optimistic-
//     concurrency conflict on the second update — especially with the
//     fake client used by tests.
//
// StartedAt is still recorded so observability of long-running future
// PodSpawn renderers stays meaningful — it's set in-memory at dispatch,
// FinishedAt at outcome, and both persist together.
func (r *Reconciler) runRender(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender) (ctrl.Result, error) {
	now := metav1.NewTime(time.Now())
	cr.Status.Phase = spiceboxv1alpha1.ArtifactRenderPhaseRendering
	cr.Status.StartedAt = &now
	cr.Status.ObservedGeneration = cr.Generation

	renderer, ok := registry.ByKind(cr.Spec.Kind)
	if !ok {
		return r.markFailed(ctx, cr, spiceboxv1alpha1.ReasonArtifactRenderRendererUnknown,
			fmt.Sprintf("no renderer registered for kind %q", cr.Spec.Kind))
	}
	if renderer.ExecutionMode() != channelassets.ExecutionModeInProcess {
		return r.markFailed(ctx, cr, spiceboxv1alpha1.ReasonArtifactRenderRendererUnknown,
			fmt.Sprintf("renderer %q ExecutionMode=%s not supported in v1",
				cr.Spec.Kind, renderer.ExecutionMode()))
	}

	if cr.Spec.PayloadRef != "" {
		verdict, err := r.payloadRefInScope(ctx, cr)
		if err != nil {
			// Not a refusal: the owning session could not be read. Nothing is
			// read; the error requeues the render and is logged here with the
			// render's identity so the stall is findable.
			log.FromContext(ctx).Info("artifactrender: cannot verify payloadRef owner, not reading it",
				"namespace", cr.Namespace, "name", cr.Name, "err", err.Error())
			return ctrl.Result{}, err
		}
		if verdict != nil && errors.Is(verdict, errOwnerSessionNotFound) && withinOwnerGrace(cr) {
			log.FromContext(ctx).Info("artifactrender: owning AgentSession not found yet, retrying",
				"namespace", cr.Namespace, "name", cr.Name, "reason", verdict.Error(), "retryAfter", ownerNotFoundRetry.String())
			return ctrl.Result{RequeueAfter: ownerNotFoundRetry}, nil
		}
		if verdict != nil {
			log.FromContext(ctx).Info("artifactrender: refusing out-of-scope payloadRef",
				"namespace", cr.Namespace, "name", cr.Name, "payloadRef", cr.Spec.PayloadRef, "reason", verdict.Error())
			conditions.SetFalse(cr, &cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope,
				spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope, verdict.Error())
			return r.markFailed(ctx, cr, spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope, verdict.Error())
		}
		conditions.SetTrue(cr, &cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope,
			spiceboxv1alpha1.ReasonArtifactRenderPayloadRefVerified)
	}
	payload, err := r.readPayload(ctx, cr, min(renderer.MaxInputSize(), r.absoluteCap()))
	if err != nil {
		reason := spiceboxv1alpha1.ReasonArtifactRenderInternalError
		if errors.Is(err, channelassets.ErrTooLarge) {
			reason = spiceboxv1alpha1.ReasonArtifactRenderPayloadTooLarge
		}
		return r.markFailed(ctx, cr, reason, fmt.Sprintf("read payload: %v", err))
	}

	timeout := time.Duration(cr.Spec.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 300*time.Second {
		timeout = 300 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, rerr := renderer.Render(rctx, channelassets.Input{
		Payload:  payload,
		Filename: cr.Spec.Filename,
		AltText:  cr.Spec.AltText,
	})
	if rerr != nil {
		reason := spiceboxv1alpha1.ReasonArtifactRenderRendererError
		switch {
		case errors.Is(rerr, context.DeadlineExceeded):
			reason = spiceboxv1alpha1.ReasonArtifactRenderTimeout
		case errors.Is(rerr, channelassets.ErrMalformedPayload):
			reason = spiceboxv1alpha1.ReasonArtifactRenderMalformedInput
		}
		return r.markFailed(ctx, cr, reason, rerr.Error())
	}

	if int64(len(out.Bytes)) > renderer.MaxOutputSize() || int64(len(out.Bytes)) > r.absoluteCap() {
		return r.markFailed(ctx, cr, spiceboxv1alpha1.ReasonArtifactRenderOutputTooLarge,
			fmt.Sprintf("output %d bytes exceeds limits (renderer max %d, operator absolute %d)",
				len(out.Bytes), renderer.MaxOutputSize(), r.absoluteCap()))
	}

	key := path.Join("artifactrender", cr.Namespace, cr.Name, "out")
	ref, perr := r.Store.Put(ctx, key, bytes.NewReader(out.Bytes))
	if perr != nil {
		return r.markFailed(ctx, cr, spiceboxv1alpha1.ReasonArtifactRenderInternalError,
			fmt.Sprintf("artifactstore.Put: %v", perr))
	}

	finished := metav1.NewTime(time.Now())
	cr.Status.Phase = spiceboxv1alpha1.ArtifactRenderPhaseReady
	cr.Status.OutputRef = string(ref)
	cr.Status.OutputMIME = out.MIME
	cr.Status.OutputSize = int64(len(out.Bytes))
	cr.Status.OutputFilename = out.Filename
	cr.Status.Warnings = toCRWarnings(out.Warnings)
	cr.Status.FinishedAt = &finished
	conditions.SetTrue(cr, &cr.Status.Conditions,
		spiceboxv1alpha1.ArtifactRenderConditionReady,
		spiceboxv1alpha1.ReasonArtifactRenderRendered)
	return ctrl.Result{}, r.Client.Status().Update(ctx, cr)
}

// markFailed transitions to Failed with reason+msg and persists in a
// single Status().Update.
func (r *Reconciler) markFailed(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender, reason, msg string) (ctrl.Result, error) {
	finished := metav1.NewTime(time.Now())
	cr.Status.Phase = spiceboxv1alpha1.ArtifactRenderPhaseFailed
	cr.Status.FailureReason = reason
	cr.Status.FailureMessage = msg
	cr.Status.FinishedAt = &finished
	conditions.SetFalse(cr, &cr.Status.Conditions,
		spiceboxv1alpha1.ArtifactRenderConditionReady, reason, msg)
	return ctrl.Result{}, r.Client.Status().Update(ctx, cr)
}

// readPayload returns the input bytes from inline Spec.Payload or by
// fetching Spec.PayloadRef from the artifactstore. Exactly one must be
// set. Input over limit is channelassets.ErrTooLarge, and a payloadRef is
// never read past it: the object's size is whatever was stored.
func (r *Reconciler) readPayload(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender, limit int64) ([]byte, error) {
	if len(cr.Spec.Payload) > 0 && cr.Spec.PayloadRef != "" {
		return nil, errors.New("spec: only one of payload or payloadRef may be set")
	}
	if len(cr.Spec.Payload) > 0 {
		if int64(len(cr.Spec.Payload)) > limit {
			return nil, fmt.Errorf("%w: input is %d bytes, limit %d", channelassets.ErrTooLarge, len(cr.Spec.Payload), limit)
		}
		return cr.Spec.Payload, nil
	}
	if cr.Spec.PayloadRef != "" {
		// runRender verified the ref (owner, owner UID, key) and
		// recorded it on this generation before calling here; refuse to read
		// on any path that did not.
		if !payloadRefVerified(cr) {
			return nil, errors.New("spec.payloadRef has not been verified against its owning session")
		}
		rc, err := r.Store.Get(ctx, artifactstore.Ref(cr.Spec.PayloadRef))
		if err != nil {
			return nil, fmt.Errorf("artifactstore.Get: %w", err)
		}
		defer rc.Close()
		b, err := channelassets.ReadAtMost(rc, limit)
		if err != nil {
			return nil, fmt.Errorf("read payloadRef: %w", err)
		}
		return b, nil
	}
	return nil, errors.New("spec: payload and payloadRef both empty")
}

func (r *Reconciler) absoluteCap() int64 {
	if r.MaxOutputAbsolute <= 0 {
		return channelassets.MaxArtifactBytes
	}
	return r.MaxOutputAbsolute
}

// payloadRefInScope decides whether spec.payloadRef may be read or deleted on
// this render's behalf. verdict is non-nil with the reason when the ref is
// refused; err is non-nil only when the owning session could not be read, in
// which case nothing is decided and the caller must not touch the ref.
//
// r.Store is the operator's unrestricted store and spec.payloadRef is written
// by whoever created the CR. Without this check a session runner — whose Role
// grants artifactrenders create — could name another session's (or another
// namespace's) artifact, have it rendered into an output its own token may
// fetch, and have it deleted on finalize. The admission webhook allows a runner
// only the ref it uploaded for this render; this check runs regardless, so a
// webhook that is down or unregistered is not a bypass:
//
//   - The render must have exactly one AgentSession owner
//     (v1alpha1.SoleAgentSessionOwner). Two owners belong to neither.
//   - That owner's UID must be the live AgentSession's. The ownerReference is
//     written by the creator, so a name alone is only a claim; the UID binds
//     it to the session the API server actually holds under that name.
//   - The ref must be a render INPUT of that session (payloadRefOwner): the
//     runner's upload for this very render, or the copy the workshop draft
//     route stores for one. The session's other artifacts are refused too,
//     since finalize deletes what the ref names.
//
// An owner that no longer exists is refused here. finalize handles that case
// itself, because a render is normally finalized AFTER its session is gone.
func (r *Reconciler) payloadRefInScope(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender) (verdict, err error) {
	owner, verdict := payloadRefOwner(r.Store, cr)
	if verdict != nil {
		return verdict, nil
	}
	var live spiceboxv1alpha1.AgentSession
	if err := r.sessionReader().Get(ctx, client.ObjectKey{Namespace: cr.Namespace, Name: owner.Name}, &live); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("spec.payloadRef refused: %w: %s/%s does not exist", errOwnerSessionNotFound, cr.Namespace, owner.Name), nil
		}
		return nil, fmt.Errorf("read owning AgentSession %s/%s: %w", cr.Namespace, owner.Name, err)
	}
	if live.UID != owner.UID {
		return fmt.Errorf("spec.payloadRef refused: ownerReference names AgentSession %s/%s with UID %q, but the live session's UID is %q",
			cr.Namespace, owner.Name, owner.UID, live.UID), nil
	}
	return nil, nil
}

// sessionReader is the reader used for the owning AgentSession: APIReader when
// set, else Client.
func (r *Reconciler) sessionReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// withinOwnerGrace reports whether cr is young enough that a missing owning
// session is still treated as a race rather than a verdict.
func withinOwnerGrace(cr *spiceboxv1alpha1.ArtifactRender) bool {
	return time.Since(cr.CreationTimestamp.Time) < ownerNotFoundGrace
}

// backfillPayloadRefScope verifies, once, a payloadRef render that reached
// Ready or Failed without a PayloadRefInScope condition — one rendered by an
// operator that predates the check. Without the condition, finalize could
// never delete its payloadRef once the session is gone, and every such render
// would leak its input object. Nothing is re-rendered: only the condition is
// recorded, from the same check runRender applies (sole AgentSession owner,
// live session UID, key).
//
// It never widens deletion: a render whose session is already gone cannot be
// verified, so it is recorded False and its payloadRef stays orphaned in the
// store, logged with the render's identity. A failed read of the session
// decides nothing and is retried.
func (r *Reconciler) backfillPayloadRefScope(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender) (ctrl.Result, error) {
	if cr.Spec.PayloadRef == "" ||
		conditions.Find(cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope) != nil {
		return ctrl.Result{}, nil
	}
	verdict, err := r.payloadRefInScope(ctx, cr)
	if err != nil {
		log.FromContext(ctx).Info("artifactrender backfill: cannot verify payloadRef owner, retrying",
			"namespace", cr.Namespace, "name", cr.Name, "err", err.Error())
		return ctrl.Result{}, err
	}
	if verdict != nil {
		log.FromContext(ctx).Info("artifactrender backfill: payloadRef cannot be verified; it will be left orphaned in the artifact store when this render is deleted",
			"namespace", cr.Namespace, "name", cr.Name, "payloadRef", cr.Spec.PayloadRef, "reason", verdict.Error())
		conditions.SetFalse(cr, &cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope,
			spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope, verdict.Error())
	} else {
		conditions.SetTrue(cr, &cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope,
			spiceboxv1alpha1.ReasonArtifactRenderPayloadRefVerified)
	}
	return ctrl.Result{}, r.Client.Status().Update(ctx, cr)
}

// payloadRefOwner is the part of the scope check that needs no API read: the
// sole AgentSession owner and the key the ref resolves to. verdict is non-nil
// when either fails.
func payloadRefOwner(store artifactstore.Store, cr *spiceboxv1alpha1.ArtifactRender) (metav1.OwnerReference, error) {
	owner, ok := spiceboxv1alpha1.SoleAgentSessionOwner(cr.OwnerReferences)
	if !ok {
		return metav1.OwnerReference{}, fmt.Errorf("spec.payloadRef refused: ArtifactRender %s/%s does not have exactly one AgentSession owner to scope it to", cr.Namespace, cr.Name)
	}
	ref := artifactstore.Ref(cr.Spec.PayloadRef)
	uploadErr := artifactstore.RequireRenderInput(store, cr.Namespace, owner.Name, cr.Name, ref)
	if uploadErr == nil {
		return owner, nil
	}
	// The other input a render may own: the redacted page screenshot the
	// operator stored for one of the owning session's interaction requests,
	// under that session's screenshot prefix (artifacts.StoreInteractionScreenshot).
	if artifacts.RequireInteractionScreenshotInput(store, cr, owner.Name, ref) == nil {
		return owner, nil
	}
	if err := artifactstore.RequireSessionScope(store, cr.Namespace, owner.Name, ref); err != nil {
		return metav1.OwnerReference{}, fmt.Errorf("spec.payloadRef refused, a render may only read an input stored for it by its owning session: %w", err)
	}
	// In scope, so the key resolved above and starts with "<ns>/<session>/".
	key, err := store.Key(ref)
	if err != nil || !strings.HasPrefix(key, path.Join(cr.Namespace, owner.Name, artifactstore.WorkshopRenderInputDir)+"/") {
		return metav1.OwnerReference{}, fmt.Errorf("spec.payloadRef refused, it names an artifact of the session that is not a render input: %w", uploadErr)
	}
	return owner, nil
}

// payloadRefVerified reports whether the CURRENT spec.payloadRef was verified
// against the live owning session, by runRender or the upgrade backfill. A
// spec change bumps the generation and invalidates it.
//
// So does a delete: the API server bumps metadata.generation once when it
// marks an object with finalizers as deleting, and finalize only ever sees the
// render after that. On a deleting render, a record exactly one generation
// behind is therefore still about this spec. Two behind is not: the spec
// changed as well.
func payloadRefVerified(cr *spiceboxv1alpha1.ArtifactRender) bool {
	c := conditions.Find(cr.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope)
	if c == nil || c.Status != metav1.ConditionTrue {
		return false
	}
	return c.ObservedGeneration == cr.Generation ||
		(!cr.DeletionTimestamp.IsZero() && c.ObservedGeneration == cr.Generation-1)
}

// mayDeletePayloadRef decides whether finalize may delete spec.payloadRef.
//
// A render is usually finalized because its session was deleted and the
// ownerReference cascade reaped it, so the owning session is normally GONE by
// now and its UID cannot be compared. In that case the render's own record is
// used instead: PayloadRefInScope=True is set for a spec only after matching
// the owner's UID against the live session, and neither the spec nor that
// status is writable by a runner (the runner Role grants create but no update
// and no status write). A render that never passed that check — refused, or
// never rendered — keeps its payloadRef bytes: deleting nothing is the
// fail-closed direction, and the key is one of the owning session's render
// inputs.
//
// A live session under the owner's name with a DIFFERENT UID is the same case:
// session names are reused (channel-attached ones are deterministic), so the
// owner may be gone and its name taken before this runs. A forged UID lands
// here too, and is refused, because it can never have been verified.
//
// When the owner itself is still there, its UID matches live, exactly as on
// the render path, and no record is needed.
func (r *Reconciler) mayDeletePayloadRef(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender) (verdict, err error) {
	owner, verdict := payloadRefOwner(r.Store, cr)
	if verdict != nil {
		return verdict, nil
	}
	var live spiceboxv1alpha1.AgentSession
	switch err := r.sessionReader().Get(ctx, client.ObjectKey{Namespace: cr.Namespace, Name: owner.Name}, &live); {
	case err == nil:
		if live.UID != owner.UID && !payloadRefVerified(cr) {
			return fmt.Errorf("ownerReference names AgentSession %s/%s with UID %q, but the live session's UID is %q, and this render never verified its payloadRef against the session it names",
				cr.Namespace, owner.Name, owner.UID, live.UID), nil
		}
		return nil, nil
	case apierrors.IsNotFound(err):
		if !payloadRefVerified(cr) {
			return fmt.Errorf("owning AgentSession %s/%s is gone and this render never verified its payloadRef against it while the session was live, so the payloadRef is left orphaned in the artifact store rather than deleted unverified", cr.Namespace, owner.Name), nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("read owning AgentSession %s/%s: %w", cr.Namespace, owner.Name, err)
	}
}

// finalize deletes the rendered output bytes from the artifactstore
// (and PayloadRef bytes if any), then drops the finalizer.
func (r *Reconciler) finalize(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cr, spiceboxv1alpha1.FinalizerArtifactRender) {
		return ctrl.Result{}, nil
	}
	if cr.Status.OutputRef != "" {
		if err := r.Store.Delete(ctx, artifactstore.Ref(cr.Status.OutputRef)); err != nil {
			return ctrl.Result{}, fmt.Errorf("delete output bytes: %w", err)
		}
	}
	if cr.Spec.PayloadRef != "" {
		// An out-of-scope payloadRef is never deleted: it names bytes this
		// render cannot show it owns. It is logged and skipped rather than
		// returned, so the finalizer still comes off and the CR does not wedge
		// in Terminating — the refusal was already surfaced as Failed (and
		// PayloadRefInScope=False) on render. A failed READ of the owning
		// session decides nothing, so it is returned and retried.
		verdict, err := r.mayDeletePayloadRef(ctx, cr)
		switch {
		case err != nil:
			log.FromContext(ctx).Info("artifactrender finalize: cannot verify payloadRef owner, retrying",
				"namespace", cr.Namespace, "name", cr.Name, "err", err.Error())
			return ctrl.Result{}, err
		case verdict != nil:
			log.FromContext(ctx).Info("artifactrender finalize: not deleting payloadRef that is out of scope or was never verified",
				"namespace", cr.Namespace, "name", cr.Name, "payloadRef", cr.Spec.PayloadRef, "reason", verdict.Error())
		default:
			if err := r.Store.Delete(ctx, artifactstore.Ref(cr.Spec.PayloadRef)); err != nil {
				return ctrl.Result{}, fmt.Errorf("delete payload bytes: %w", err)
			}
		}
	}
	controllerutil.RemoveFinalizer(cr, spiceboxv1alpha1.FinalizerArtifactRender)
	if err := r.Client.Update(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager wires the controller into mgr. A render is replaced by a
// write to its session, not to itself, so the session is watched too.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&spiceboxv1alpha1.ArtifactRender{}).
		Watches(&spiceboxv1alpha1.AgentSession{},
			handler.EnqueueRequestsFromMapFunc(r.keyedRendersOf),
			builder.WithPredicates(activeWidgetsChanged)).
		Complete(r)
}
