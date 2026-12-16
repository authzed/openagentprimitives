// Package artifactrender holds the ArtifactRender admission webhook. An
// ArtifactRender is an instruction the operator follows with its OWN,
// unrestricted artifact store: it reads spec.payloadRef, renders the bytes
// under an output the owning session may read back, and deletes
// spec.payloadRef when the render is finalized.
//
// The runner Role grants artifactrenders create with no resourceNames, so a
// compromised runner can write any spec and any ownerReference it likes. This
// webhook binds a runner-created render to the runner's own session and
// refuses every spec.payloadRef from a runner but one: the input uploaded for
// that same render.
//
// The binding is exact: a runner-created render carries exactly ONE
// ownerReference, and it is the runner's own AgentSession by name AND by the
// live session's UID. A second AgentSession owner is refused rather than
// ignored — every "is this render mine?" check reads the owner through
// v1alpha1.SoleAgentSessionOwner, so a render naming two sessions would
// otherwise be admitted here while a sibling counted it as its own. Owners of
// any OTHER kind are refused too: no runner path stamps one, and an owner the
// runner chose is a garbage-collection hook into an object it does not own.
//
// On payloadRef:
//
//   - A payloadRef from a runner could otherwise name any artifact, in any
//     namespace: the operator would read it into a render the attacker's own
//     token may fetch, and delete it on finalize.
//   - A runner with an input too large for the CR uploads it to the operator
//     (httpsrv's /render-input route), which stores it under a key derived
//     from the token's session and the render's name. The ref is allowed only
//     when it resolves to exactly that key (artifactstore.RequireRenderInput)
//     for this render's namespace, the requesting runner's session and this
//     render's own name.
//   - So the only object a runner can have read or deleted is one it uploaded
//     for this render. Nothing else writes in that key area, names are unique
//     in a namespace, and the session in the key comes from the authenticated
//     username here and from the session token at upload.
//
// The artifactrender controller independently re-checks payloadRef before it
// reads or deletes it — the sole AgentSession owner, that owner's UID against
// the live session, and the same key — so a webhook that is down or
// unregistered does not let a runner reach another artifact.
package artifactrender

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

// Path is the webhook route; must match the ValidatingWebhookConfiguration.
const Path = "/validate-artifactrender"

// saUsernamePrefix and runnerSASuffix bracket a per-session runner's
// authenticated ServiceAccount username:
// system:serviceaccount:<ns>:<session>-runner-sa. Duplicated rather than
// shared for the reason pkg/controllers/webhooks/subagentrequest gives: each
// copy is paired with its own matchConditions block. Both must stay in sync
// with BuildRunnerRBAC's `<session>-runner-sa`.
const (
	saUsernamePrefix = "system:serviceaccount:"
	runnerSASuffix   = "-runner-sa"
)

// Webhook validates ArtifactRender create/update admission requests.
type Webhook struct {
	// reader looks up the runner's own AgentSession so the ownerReference's
	// UID can be matched against the live object. The operator passes its
	// uncached API reader: a session deleted and recreated under the same name
	// has a new UID, and a stale cache would vouch for the old one.
	reader client.Reader
	// store resolves a payloadRef to its key; nothing is read from it here.
	store   artifactstore.Store
	decoder admission.Decoder
}

// New constructs the webhook. reader must be non-nil; a nil reader denies
// every runner request rather than skipping the UID check. A nil store denies
// every runner payloadRef.
func New(reader client.Reader, store artifactstore.Store, d admission.Decoder) *Webhook {
	return &Webhook{reader: reader, store: store, decoder: d}
}

func (w *Webhook) Handle(ctx context.Context, req admission.Request) admission.Response {
	// DELETE carries no object to check.
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}

	// Non-runner principals (the operator, webd's workshop draft route, a
	// human with kubectl) are governed by ordinary RBAC and pass through. This
	// branch is normally unreachable — matchConditions dials this webhook for
	// runner ServiceAccounts only — and exists so a drifted registration does
	// not turn into a permissive one.
	ns, session, isRunner := runnerSession(req.UserInfo.Username)
	if !isRunner {
		return admission.Allowed("requester is not a session runner ServiceAccount")
	}
	if ns == "" || session == "" {
		// Runner-shaped by both checks, but it does not parse into a session.
		// Fail closed: a guard whose unrecognized direction is permissive is
		// not a guard.
		return admission.Denied("the requesting ServiceAccount " + req.UserInfo.Username +
			" cannot be attributed to a session, so its ArtifactRender's ownership claim cannot be verified")
	}

	var cr spiceboxv1alpha1.ArtifactRender
	if err := w.decoder.Decode(req, &cr); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	if req.Namespace != ns {
		return admission.Denied("ArtifactRender in namespace " + req.Namespace +
			" was requested by the runner of " + ns + "/" + session +
			": a session may only render artifacts in its own namespace")
	}
	if resp, ok := w.checkOwner(ctx, &cr, ns, session); !ok {
		return resp
	}
	if cr.Spec.PayloadRef != "" {
		if err := artifactstore.RequireRenderInput(w.store, ns, session, cr.Name, artifactstore.Ref(cr.Spec.PayloadRef)); err != nil {
			return admission.Denied("ArtifactRender.spec.payloadRef may only name the input this session uploaded for this render, " +
				"because the operator reads and deletes it with its own artifact store: " + err.Error())
		}
	}
	return admission.Allowed("")
}

// checkOwner enforces the one-owner rule for a render created by the runner of
// ns/session: exactly one ownerReference, an AgentSession in this API group,
// named session, carrying the live session's UID. ok is false with the
// response to return when any part fails; it fails closed when the live
// session cannot be read.
func (w *Webhook) checkOwner(ctx context.Context, cr *spiceboxv1alpha1.ArtifactRender, ns, session string) (admission.Response, bool) {
	deny := func(why string) (admission.Response, bool) {
		return admission.Denied("ArtifactRender from the runner of " + ns + "/" + session + " " + why +
			": a session may only render artifacts as itself, so its render must carry exactly one ownerReference, to its own AgentSession"), false
	}
	owner, ok := spiceboxv1alpha1.SoleAgentSessionOwner(cr.OwnerReferences)
	switch {
	case len(cr.OwnerReferences) != 1:
		return deny("carries " + strconv.Itoa(len(cr.OwnerReferences)) + " ownerReferences")
	case !ok:
		return deny("has no AgentSession ownerReference in " + spiceboxv1alpha1.SchemeBuilder.GroupVersion.Group)
	case owner.Name != session:
		return deny("claims AgentSession " + ns + "/" + owner.Name + " as its owner")
	}
	if w.reader == nil {
		logf.FromContext(ctx).Info("artifactrender webhook: no reader configured, denying runner request",
			"namespace", ns, "session", session)
		return deny("cannot be checked: the webhook has no way to read the live AgentSession")
	}
	var live spiceboxv1alpha1.AgentSession
	if err := w.reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: session}, &live); err != nil {
		if apierrors.IsNotFound(err) {
			return deny("claims AgentSession " + ns + "/" + session + ", which does not exist")
		}
		logf.FromContext(ctx).Info("artifactrender webhook: reading the runner's AgentSession failed, denying",
			"namespace", ns, "session", session, "err", err.Error())
		return admission.Errored(http.StatusInternalServerError, err), false
	}
	if owner.UID != live.UID {
		return deny("names AgentSession " + ns + "/" + session + " with UID " + string(owner.UID) +
			", which is not the live session's UID " + string(live.UID))
	}
	return admission.Response{}, true
}

// runnerSession splits a per-session runner ServiceAccount's authenticated
// username into the namespace and session it speaks for. The prefix and
// suffix are checked against the username as a WHOLE before splitting, so a
// runner-shaped username with no namespace colon reaches the fail-closed
// branch rather than the "not a runner" one; see
// pkg/controllers/webhooks/subagentrequest.runnerSession for the full
// reasoning.
func runnerSession(username string) (ns, session string, isRunner bool) {
	if !strings.HasPrefix(username, saUsernamePrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(username, saUsernamePrefix)
	if !strings.HasSuffix(rest, runnerSASuffix) {
		return "", "", false
	}
	nsPart, name, ok := strings.Cut(rest, ":")
	if !ok {
		return "", "", true
	}
	return nsPart, strings.TrimSuffix(name, runnerSASuffix), true
}
