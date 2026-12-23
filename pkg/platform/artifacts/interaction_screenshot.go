package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/util/validation"

	"path"
	"strings"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

// The keys that tie a redacted page screenshot's ArtifactRender to the one
// interaction request it was taken for. The screenshot is found BY THE REQUEST
// (session + requestRef), never by an artifact id or render name, so neither
// ever has to leave the server.
const (
	// LabelInteractionScreenshotRequest selects the renders taken for one
	// request; its value is the request ref, shortened to fit a label value.
	LabelInteractionScreenshotRequest = "agentprimitives.authzed.com/interaction-screenshot-request"
	// AnnotationInteractionScreenshotRequest shares its key with the label on
	// purpose: a label and an annotation live in separate maps.
	//
	// AnnotationInteractionScreenshotRequest is the full request ref, so a
	// label collision after shortening cannot serve one request's image for
	// another.
	AnnotationInteractionScreenshotRequest = "agentprimitives.authzed.com/interaction-screenshot-request"
)

// MarkInteractionScreenshot labels and annotates cr as the screenshot taken for
// requestRef. cr's owner reference already ties it to its session.
func MarkInteractionScreenshot(cr *spiceboxv1alpha1.ArtifactRender, requestRef string) {
	if cr.Labels == nil {
		cr.Labels = map[string]string{}
	}
	if cr.Annotations == nil {
		cr.Annotations = map[string]string{}
	}
	cr.Labels[LabelInteractionScreenshotRequest] = boundedname.LabelValue(requestRef)
	cr.Annotations[AnnotationInteractionScreenshotRequest] = requestRef
}

// IsInteractionScreenshot reports whether cr is a redacted page screenshot
// taken for an interaction request, of any session or request. Such an image
// is private to the people who can decide that request: it is never a
// session deliverable, never attachable to a reply, and never published to a
// channel. Every path that treats a session's renders as deliverables checks
// this first.
func IsInteractionScreenshot(cr *spiceboxv1alpha1.ArtifactRender) bool {
	return cr != nil && cr.Annotations[AnnotationInteractionScreenshotRequest] != ""
}

// InteractionScreenshotSelector selects the renders labeled for requestRef.
// IsInteractionScreenshotFor must still be checked on each.
func InteractionScreenshotSelector(requestRef string) client.MatchingLabels {
	return client.MatchingLabels{LabelInteractionScreenshotRequest: boundedname.LabelValue(requestRef)}
}

// IsInteractionScreenshotFor reports whether cr is the screenshot taken for
// exactly this session's request: its full request annotation matches and its
// controlling owner is the session.
func IsInteractionScreenshotFor(cr *spiceboxv1alpha1.ArtifactRender, session, requestRef string) bool {
	if cr.Annotations[AnnotationInteractionScreenshotRequest] != requestRef {
		return false
	}
	for _, o := range cr.OwnerReferences {
		if o.Kind == "AgentSession" && o.Controller != nil && *o.Controller {
			return o.Name == session
		}
	}
	return false
}

// Interaction screenshot storage. The image bytes live ONLY in the artifact
// store, under the session's own key prefix; the ArtifactRender records a
// reference to them (Spec.PayloadRef), never the bytes, so nobody who can read
// cluster objects can read the image. The render's finalizer deletes the
// stored bytes, and its owner reference deletes the render with the session.
const (
	// InteractionScreenshotFilename is the stored image's file name.
	InteractionScreenshotFilename = "page.png"
	// InteractionScreenshotAltText describes the stored image.
	InteractionScreenshotAltText = "current page (credential fields redacted)"
	// InteractionScreenshotRendererKind is the renderer that serves it.
	InteractionScreenshotRendererKind = "image"
)

// InteractionScreenshotKey is the artifact-store key for one stored screenshot:
// under "<ns>/<session>/", the per-session layout every session-scoped key in
// the store shares, with a fresh id so two uploads never collide.
func InteractionScreenshotKey(ns, session, id string) string {
	return path.Join(ns, session, "interaction-screenshot", id, InteractionScreenshotFilename)
}

// InteractionScreenshotPrefix is the artifact-store prefix every stored
// screenshot of the session lives under, with a trailing slash.
func InteractionScreenshotPrefix(ns, session string) string {
	return path.Join(ns, session, "interaction-screenshot") + "/"
}

// RequireInteractionScreenshotInput returns nil only when cr is shaped as the
// screenshot render of its session's request and ref names a screenshot
// stored under that session's prefix: the render carries the request
// annotation, its name is the one InteractionScreenshotRenderName gives that
// (session, request), and the key is "<prefix><id>/page.png". It is the
// interaction-screenshot counterpart of artifactstore.RequireRenderInput, for
// the artifactrender controller's payloadRef scope check.
//
// The key carries a random id rather than the render's name (two concurrent
// stores of one request must not delete each other's bytes), so the binding
// is to the session's screenshot prefix, not to one stored object. A render
// that passes reads or deletes a screenshot of its own session and no other.
func RequireInteractionScreenshotInput(store artifactstore.Store, cr *spiceboxv1alpha1.ArtifactRender, session string, ref artifactstore.Ref) error {
	if store == nil {
		return errors.New("no artifact store configured, so a stored screenshot cannot be recognized")
	}
	requestRef := cr.Annotations[AnnotationInteractionScreenshotRequest]
	if requestRef == "" {
		return fmt.Errorf("render %s/%s is not an interaction screenshot", cr.Namespace, cr.Name)
	}
	if want := InteractionScreenshotRenderName(session, requestRef); cr.Name != want {
		return fmt.Errorf("render %s/%s is not named as the screenshot of its request (want %s)", cr.Namespace, cr.Name, want)
	}
	key, err := store.Key(ref)
	if err != nil {
		return fmt.Errorf("artifact ref %q does not resolve in this artifact store: %w", ref, err)
	}
	id, ok := strings.CutPrefix(key, InteractionScreenshotPrefix(cr.Namespace, session))
	if !ok {
		return fmt.Errorf("artifact %q is not a screenshot stored for session %s/%s", ref, cr.Namespace, session)
	}
	id, ok = strings.CutSuffix(id, "/"+InteractionScreenshotFilename)
	if !ok || id == "" || strings.Contains(id, "/") {
		return fmt.Errorf("artifact %q is not a screenshot stored for session %s/%s", ref, cr.Namespace, session)
	}
	return nil
}

// NewInteractionScreenshotRender builds the ArtifactRender for a screenshot
// already stored at payloadRef: owned by the session (by UID), marked as the
// screenshot of requestRef, holding the reference and no bytes.
func NewInteractionScreenshotRender(ns, session string, sessionUID types.UID, requestRef, artifactID string, payloadRef string) *spiceboxv1alpha1.ArtifactRender {
	cr := NewRender(InteractionScreenshotRenderName(session, requestRef), ns, session, sessionUID, artifactID, spiceboxv1alpha1.ArtifactRenderSpec{
		Kind:       InteractionScreenshotRendererKind,
		PayloadRef: payloadRef,
		Filename:   InteractionScreenshotFilename,
		AltText:    InteractionScreenshotAltText,
	}, nil)
	MarkInteractionScreenshot(cr, requestRef)
	return cr
}

// ErrInteractionScreenshotExists reports a request that already has a stored
// screenshot.
var ErrInteractionScreenshotExists = errors.New("a screenshot is already stored for this request")

// ErrInteractionScreenshotNoSession reports a session that is gone or being
// deleted, which could not own what would be stored.
var ErrInteractionScreenshotNoSession = errors.New("the session is gone or being deleted")

// StoreInteractionScreenshot stores png as the screenshot of the session's
// request: the bytes go to store under the session's own prefix, and an
// ArtifactRender owned by the live AgentSession (by UID) records a reference
// to them. If recording fails the stored bytes are deleted, so nothing is left
// without an owner to delete it. One screenshot per request.
//
// The operator's write-only /interaction-screenshot route is the production
// caller; the runner never holds store credentials.
func StoreInteractionScreenshot(ctx context.Context, c client.Client, store artifactstore.Store, ns, session, requestRef string, png []byte) error {
	var as spiceboxv1alpha1.AgentSession
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: session}, &as); err != nil {
		if apierrors.IsNotFound(err) {
			return ErrInteractionScreenshotNoSession
		}
		return fmt.Errorf("get AgentSession: %w", err)
	}
	if !as.DeletionTimestamp.IsZero() {
		return ErrInteractionScreenshotNoSession
	}
	var existing spiceboxv1alpha1.ArtifactRenderList
	if err := c.List(ctx, &existing, client.InNamespace(ns), InteractionScreenshotSelector(requestRef)); err != nil {
		return fmt.Errorf("list renders: %w", err)
	}
	for i := range existing.Items {
		if IsInteractionScreenshotFor(&existing.Items[i], session, requestRef) {
			return ErrInteractionScreenshotExists
		}
	}
	ref, err := store.Put(ctx, InteractionScreenshotKey(ns, session, uuid.NewString()), bytes.NewReader(png))
	if err != nil {
		return fmt.Errorf("store bytes: %w", err)
	}
	cr := NewInteractionScreenshotRender(ns, session, as.UID, requestRef, uuid.NewString(), string(ref))
	if err := c.Create(ctx, cr); err != nil {
		// The cleanup must not share ctx: a request cancelled between the
		// upload and the create fails the create with that cancellation, and
		// a delete on the same ctx would fail with it too, leaving the bytes
		// with no render and no owner to remove them.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unownedBytesCleanupTimeout)
		derr := store.Delete(dctx, ref)
		cancel()
		var cleanupErr error
		if derr != nil {
			cleanupErr = fmt.Errorf("deleting the unowned bytes at %s failed: %w", ref, derr)
		}
		// The render's name is fixed per request, so a concurrent store of the
		// same request that got there first shows up here.
		if apierrors.IsAlreadyExists(err) {
			return errors.Join(ErrInteractionScreenshotExists, cleanupErr)
		}
		return errors.Join(fmt.Errorf("create render: %w", err), cleanupErr)
	}
	return nil
}

// unownedBytesCleanupTimeout bounds the delete of bytes whose render could not
// be recorded. It runs detached from the request's cancellation, so it needs
// its own bound.
const unownedBytesCleanupTimeout = 10 * time.Second

// InteractionScreenshotRenderName is the one render name a request's
// screenshot can have: fixed per (session, request), so two stores of the same
// request cannot both create one — the second fails with AlreadyExists. The
// request ref is hashed, because it is not a valid object name.
func InteractionScreenshotRenderName(session, requestRef string) string {
	sum := sha256.Sum256([]byte(requestRef))
	return boundedname.Shorten(renderNamePrefix+session+"-shot-"+hex.EncodeToString(sum[:8]), validation.DNS1123SubdomainMaxLength)
}
