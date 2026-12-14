// Package artifactrender holds the ArtifactRender admission webhook. An
// ArtifactRender is an instruction the operator follows with its OWN,
// unrestricted artifact store: it reads spec.payloadRef, renders the bytes
// under an output the owning session may read back, and deletes
// spec.payloadRef when the render is finalized.
//
// The runner Role grants artifactrenders create with no resourceNames, so a
// compromised runner can write any spec and any ownerReference it likes. This
// webhook binds a runner-created render to the runner's own session and
// refuses spec.payloadRef from runners outright:
//
//   - Every runner path (artifact_prepare, the MCP-UI widget persist) builds
//     the render with inline spec.payload. The one writer of payloadRef is
//     the operator-side workshop draft route, which is not a runner.
//   - A payloadRef from a runner could otherwise name any session's
//     artifact, in any namespace: the operator would read it into a render
//     the attacker's own token may fetch, and delete it on finalize.
//
// The artifactrender controller re-checks payloadRef's scope before it reads
// or deletes, so a webhook that is down or unregistered is not a bypass.
package artifactrender

import (
	"context"
	"net/http"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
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
type Webhook struct{ decoder admission.Decoder }

// New constructs the webhook with the scheme decoder.
func New(d admission.Decoder) *Webhook { return &Webhook{decoder: d} }

func (w *Webhook) Handle(_ context.Context, req admission.Request) admission.Response {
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
	if owner := AgentSessionOwnerName(&cr); owner != session {
		return admission.Denied("ArtifactRender claims AgentSession " + req.Namespace + "/" + owner +
			" as its owner but the request is from the runner of " + ns + "/" + session +
			": a session may only render artifacts as itself")
	}
	if cr.Spec.PayloadRef != "" {
		return admission.Denied("ArtifactRender.spec.payloadRef may not be set by a session runner: " +
			"the operator reads and deletes it with its own artifact store, so a runner must supply its bytes inline in spec.payload")
	}
	return admission.Allowed("")
}

// AgentSessionOwnerName returns the name of cr's AgentSession ownerReference
// in this API group, or "" when there is none. Exported so the artifactrender
// controller scopes spec.payloadRef by the same owner this webhook binds.
func AgentSessionOwnerName(cr *spiceboxv1alpha1.ArtifactRender) string {
	group := spiceboxv1alpha1.SchemeBuilder.GroupVersion.Group
	for _, o := range cr.OwnerReferences {
		if o.Kind == "AgentSession" && strings.HasPrefix(o.APIVersion, group+"/") {
			return o.Name
		}
	}
	return ""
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
