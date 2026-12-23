// Package browsertoolbox records, on a BrowserToolbox, who marked each of its
// sites unattended.
//
// An unattended site is granted to a browsing session without anyone being
// asked, so the audit record of that grant names the person whose setting
// stood in for the question. Only admission knows who that is: the API server
// authenticates the requester and puts them on the admission request, and
// nothing a client writes into the object can be trusted for it. This is the
// repo's one MUTATING webhook, because the record has to land on the object at
// the moment the marking is admitted and an admission webhook cannot write
// status.
//
// The handler never refuses anything. It recomputes
// v1alpha1.AnnotationBrowserUnattendedMarkedBy from the STORED object and the
// requester, and replaces whatever the request carried:
//
//   - a site that becomes unattended (newly added as such, or flipped from
//     attended) is recorded as marked by the requester;
//   - a site that was already unattended keeps its stored record, or stays
//     unrecorded if it had none (a toolbox marked before this existed);
//     re-asserting a marking is not making it;
//   - a site that is no longer unattended loses its record, so marking it again
//     later is a new event;
//   - a client value, set, edited or removed, is discarded either way.
//
// A delete and recreate is a CREATE with nothing stored, so every unattended
// site is recorded as marked by whoever recreated it.
//
// # Server-side apply
//
// A mutation made during a client's apply is attributed by the API server to
// that client's field manager, so the key is in the client's managed fields
// although the client never sent it. That does not break the SSA rule that a
// byte-identical re-apply is a no-op: the re-apply drops the key (the client
// "owns" it and did not send it), this handler then restores exactly the
// stored value, the object equals what is stored, and nothing is written. The
// envtest in this package applies the same manifest twice and asserts the
// resourceVersion does not move.
//
// # Failure policy
//
// Fail, narrowed by matchConditions to a request whose object has an
// unattended site or carries the annotation (config/manager/webhook.yaml). A
// request that could set the record therefore either reaches this handler or
// is refused, and an operator outage blocks only writes to unattended
// markings, never the rest of a BrowserToolbox's life.
package browsertoolbox

import (
	"context"
	"encoding/json"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// Path is where the operator serves this webhook; it must match the
// MutatingWebhookConfiguration in config/manager/webhook.yaml.
const Path = "/mutate-browsertoolbox-unattended"

// Handler stamps v1alpha1.AnnotationBrowserUnattendedMarkedBy.
type Handler struct {
	Decoder admission.Decoder
}

// New returns the handler.
func New(dec admission.Decoder) *Handler { return &Handler{Decoder: dec} }

// Handle implements admission.Handler.
func (h *Handler) Handle(ctx context.Context, req admission.Request) admission.Response {
	var tb v1.BrowserToolbox
	if err := h.Decoder.Decode(req, &tb); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	var old *v1.BrowserToolbox
	if req.Operation == admissionv1.Update && len(req.OldObject.Raw) > 0 {
		old = &v1.BrowserToolbox{}
		if err := h.Decoder.DecodeRaw(req.OldObject, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}

	marks, dropped := MarksFor(old, &tb, req.UserInfo.Username)
	if dropped != nil {
		// A stored record that does not parse cannot be carried; its sites are
		// left unrecorded rather than attributed to this requester, who did not
		// mark them.
		log.FromContext(ctx).Info("browsertoolbox unattended-marks: stored record does not parse; carried sites stay unrecorded",
			"browsertoolbox", req.Namespace+"/"+req.Name, "err", dropped.Error())
	}
	value, err := v1.EncodeBrowserUnattendedMarks(marks)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if value == "" {
		delete(tb.Annotations, v1.AnnotationBrowserUnattendedMarkedBy)
	} else {
		if tb.Annotations == nil {
			tb.Annotations = map[string]string{}
		}
		tb.Annotations[v1.AnnotationBrowserUnattendedMarkedBy] = value
	}
	raw, err := json.Marshal(&tb)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, raw)
}

// MarksFor computes the record the object should carry: see the package doc
// for the rules. old is the stored object (nil on CREATE); requester is the
// authenticated username. The second return reports a stored record that did
// not parse.
func MarksFor(old, tb *v1.BrowserToolbox, requester string) (map[string]v1.BrowserUnattendedMark, error) {
	wasUnattended := map[string]bool{}
	stored := map[string]v1.BrowserUnattendedMark{}
	var parseErr error
	if old != nil {
		for _, site := range old.Spec.Access.Sites {
			if site.Unattended {
				wasUnattended[site.Host] = true
			}
		}
		stored, parseErr = v1.ParseBrowserUnattendedMarks(old.Annotations)
		if parseErr != nil {
			stored = map[string]v1.BrowserUnattendedMark{}
		}
	}
	marks := map[string]v1.BrowserUnattendedMark{}
	for _, site := range tb.Spec.Access.Sites {
		if !site.Unattended {
			continue
		}
		if wasUnattended[site.Host] {
			if m, ok := stored[site.Host]; ok {
				marks[site.Host] = m
			}
			continue
		}
		if requester != "" {
			marks[site.Host] = v1.BrowserUnattendedMark{By: requester, Kind: v1.UnattendedMarkKindOf(requester)}
		}
	}
	return marks, parseErr
}
