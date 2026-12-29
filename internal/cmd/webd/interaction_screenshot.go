package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/standing"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/parkedprompt"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/web/webui/interactionscreenshot"
)

// The interaction screenshot route's dependencies (interactionscreenshot.Deps),
// on the same value that serves the artifact viewer: it needs the same SpiceDB
// client, the same read-only memory client and the same operator fetch.
var _ interactionscreenshot.Deps = (*artifactViewDeps)(nil)

// Request reads the durable record of a request: the parked-prompt record the
// relay writes, as placed (private detail its category may not show already
// removed), and which the decision pipe itself reads.
func (d *artifactViewDeps) Request(ctx context.Context, sess channelevents.SessionRef, requestRef string) (interactionscreenshot.Request, bool, error) {
	if d.mem == nil {
		return interactionscreenshot.Request{}, false, errors.New("webd: no memory client")
	}
	c, ok, err := parkedprompt.Find(ctx, d.mem, memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name}, requestRef)
	if err != nil || !ok {
		return interactionscreenshot.Request{}, false, err
	}
	var env channelevents.Envelope
	if err := json.Unmarshal(c.Envelope, &env); err != nil {
		return interactionscreenshot.Request{}, false, fmt.Errorf("decode the recorded envelope: %w", err)
	}
	if env.Kind != channelevents.KindInteractionRequest {
		return interactionscreenshot.Request{}, false, nil
	}
	var pl channelevents.InteractionRequestPayload
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		return interactionscreenshot.Request{}, false, fmt.Errorf("decode the recorded request: %w", err)
	}
	return interactionscreenshot.Request{Payload: pl, Resolved: c.Resolved}, true, nil
}

// Standing asks standing.Decider — the decision pipe's own definition — with
// webd's SpiceDB client answering the questions.
func (d *artifactViewDeps) Standing(ctx context.Context, sess channelevents.SessionRef, req interactionscreenshot.Request, subject string) (string, error) {
	if d.spdb == nil {
		return "", errors.New("webd: no SpiceDB client to evaluate standing")
	}
	return screenshotStanding(ctx, d.spdb, sess, req, subject)
}

func screenshotStanding(ctx context.Context, c spdbStandingClient, sess channelevents.SessionRef, req interactionscreenshot.Request, subject string) (string, error) {
	cat, ok := channelinteractions.Get(req.Payload.Category)
	if !ok {
		return "", fmt.Errorf("unknown interaction category %q", req.Payload.Category)
	}
	decider, err := identity.Subject(subject).CanonicalUserID()
	if err != nil {
		return "", fmt.Errorf("derive the canonical id: %w", err)
	}
	if decider.IsZero() {
		return "", errEmptyInteractSubject
	}
	pl := req.Payload
	return standing.Decider(ctx, webdStanding{c}, standing.Question{
		Session:    authz.SessionRef{Namespace: sess.Namespace, Name: sess.Name},
		RequestRef: pl.RequestRef,
		Category:   cat,
		Request:    &pl,
		Decider:    decider,
	})
}

// webdStanding answers standing.Checks from webd's SpiceDB client, every
// check at full consistency so a just-revoked approver is refused at once.
type webdStanding struct{ c spdbStandingClient }

type spdbStandingClient interface {
	authz.ApproverChecker
	CheckInteract(ctx context.Context, ns, name string, canonicalID identity.CanonicalUserID, fullyConsistent bool) (bool, error)
}

func (s webdStanding) CheckApproverAuthorized(ctx context.Context, scope authz.SessionRef, resources []authz.ApproverResourceRef, id identity.CanonicalUserID) (bool, error) {
	return authz.CheckApproverAuthorized(ctx, s.c, scope.Namespace, scope.Name, resources, id)
}

func (s webdStanding) CheckSessionInteract(ctx context.Context, scope authz.SessionRef, id identity.CanonicalUserID, _ bool) (bool, error) {
	return s.c.CheckInteract(ctx, scope.Namespace, scope.Name, id, true)
}

func (s webdStanding) CheckOnResource(ctx context.Context, resType, resID, permission string, id identity.CanonicalUserID, _ bool) (bool, error) {
	return s.c.CheckOnResource(ctx, resType, resID, permission, id, true)
}

// Screenshot finds the render the runner stored for exactly this request of
// exactly this session — labelled by request, owned by the live AgentSession
// (by UID, so a recreated session of the same name never sees an older one's)
// — and fetches its bytes through the operator, as the artifact viewer does.
// More than one match is refused rather than guessed between.
func (d *artifactViewDeps) Screenshot(ctx context.Context, sess channelevents.SessionRef, requestRef string) ([]byte, bool, error) {
	var as spiceboxv1alpha1.AgentSession
	if err := d.k8s.Get(ctx, client.ObjectKey{Namespace: sess.Namespace, Name: sess.Name}, &as); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var list spiceboxv1alpha1.ArtifactRenderList
	if err := d.k8s.List(ctx, &list, client.InNamespace(sess.Namespace), artifacts.InteractionScreenshotSelector(requestRef)); err != nil {
		return nil, false, err
	}
	var match *spiceboxv1alpha1.ArtifactRender
	for i := range list.Items {
		cr := &list.Items[i]
		if !artifacts.IsInteractionScreenshotFor(cr, sess.Name, requestRef) || !ownedByUID(cr, as.UID) ||
			!storedByReference(cr, sess) {
			continue
		}
		if match != nil {
			return nil, false, fmt.Errorf("more than one screenshot render for the request (%s, %s)", match.Name, cr.Name)
		}
		match = cr
	}
	if match == nil {
		return nil, false, nil
	}
	body, ct, err := d.FetchRender(ctx, sess.Namespace, sess.Name, match.Name)
	if err != nil {
		return nil, false, err
	}
	if ct != "" && !strings.HasPrefix(ct, channelevents.ScreenshotMIME) {
		return nil, false, fmt.Errorf("screenshot render served %q, not %s", ct, channelevents.ScreenshotMIME)
	}
	return body, true, nil
}

func ownedByUID(cr *spiceboxv1alpha1.ArtifactRender, uid types.UID) bool {
	for _, o := range cr.OwnerReferences {
		if o.Kind == "AgentSession" && o.Controller != nil && *o.Controller {
			return o.UID == uid
		}
	}
	return false
}

// ScreenshotStanding implements chat.Deps: whether subject may see req's
// screenshot link in the web chat. The same question, and the same answer, as
// the route that serves the image.
func (d *artifactViewDeps) ScreenshotStanding(ctx context.Context, req channelevents.InteractionRequestPayload, subject string) (string, error) {
	return d.Standing(ctx, req.AgentSessionRef, interactionscreenshot.Request{Payload: req}, subject)
}

// storedByReference reports whether cr is shaped the way the operator's
// write-only route records a screenshot: no inline bytes, and a reference into
// this session's own screenshot prefix in the artifact store. A render shaped
// any other way — say one created directly by a session's runner, which may
// create renders in its namespace — is not served as a screenshot.
func storedByReference(cr *spiceboxv1alpha1.ArtifactRender, sess channelevents.SessionRef) bool {
	prefix := artifacts.InteractionScreenshotKey(sess.Namespace, sess.Name, "")
	prefix = strings.TrimSuffix(prefix, artifacts.InteractionScreenshotFilename)
	return len(cr.Spec.Payload) == 0 && cr.Spec.PayloadRef != "" && strings.Contains(cr.Spec.PayloadRef, "/"+prefix)
}
