package artifacts

import (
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
