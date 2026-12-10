package v1alpha1

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// AnnotationBrowserUnattendedMarkedBy records, on a BrowserToolbox, who marked
// each of its sites unattended. The value is a JSON object keyed by the site's
// host: {"app.example.com":{"by":"alice@example.com","kind":"user"}}.
//
// It is written ONLY by the operator's mutating admission webhook
// (pkg/controllers/webhooks/browsertoolbox), from the authenticated requester
// the API server puts on the admission request, never from anything the
// client sent. The webhook recomputes the whole value on every create and
// update that touches unattended sites or carries this annotation, from the
// stored object and the requester, so a client that sets, edits or removes it
// has its value replaced. A record is set once, when a site becomes
// unattended, and carried unchanged while it stays so; removing the marking
// drops it, and marking the site again records whoever does that.
//
// An annotation rather than status because an admission webhook cannot write
// status: a status change on a main-resource request is discarded by the API
// server, and only admission sees who is asking. See the webhook package for
// why a byte-identical re-apply stays a no-op even though the client's field
// manager is recorded against the key.
const AnnotationBrowserUnattendedMarkedBy = "agentprimitives.authzed.com/unattended-marked-by"

// Requester kinds recorded on a BrowserUnattendedMark.
const (
	// UnattendedMarkedByUser is a person: any requester the API server did not
	// authenticate as a service account or a system identity.
	UnattendedMarkedByUser = "user"
	// UnattendedMarkedByServiceAccount is a Kubernetes service account. A GitOps
	// controller applying a manifest is one, and is recorded as itself: the
	// person who committed the manifest is not visible at admission.
	UnattendedMarkedByServiceAccount = "serviceaccount"
	// UnattendedMarkedBySystem is any other system: identity (a node, the
	// API server's own loopback client).
	UnattendedMarkedBySystem = "system"
)

// UnattendedMarkNotRecorded is what an audit record says when a site is
// unattended and nothing recorded who marked it: the site was marked before
// this record existed, or the toolbox was created while it could not be
// captured. Never a guess at who it might have been.
const UnattendedMarkNotRecorded = "not recorded"

// BrowserUnattendedMark is who marked one site unattended.
type BrowserUnattendedMark struct {
	// By is the requester's username as the API server authenticated it.
	By string `json:"by"`
	// Kind classifies By: user, serviceaccount or system.
	Kind string `json:"kind"`
}

// UnattendedMarkKindOf classifies an authenticated Kubernetes username.
func UnattendedMarkKindOf(username string) string {
	switch {
	case strings.HasPrefix(username, "system:serviceaccount:"):
		return UnattendedMarkedByServiceAccount
	case strings.HasPrefix(username, "system:"):
		return UnattendedMarkedBySystem
	default:
		return UnattendedMarkedByUser
	}
}

// ParseBrowserUnattendedMarks reads AnnotationBrowserUnattendedMarkedBy from a
// BrowserToolbox's annotations. A missing annotation is an empty map; a value
// that does not parse is an error, and a caller treats every site as not
// recorded rather than guessing.
func ParseBrowserUnattendedMarks(annotations map[string]string) (map[string]BrowserUnattendedMark, error) {
	raw, ok := annotations[AnnotationBrowserUnattendedMarkedBy]
	if !ok || strings.TrimSpace(raw) == "" {
		return map[string]BrowserUnattendedMark{}, nil
	}
	var marks map[string]BrowserUnattendedMark
	if err := json.Unmarshal([]byte(raw), &marks); err != nil {
		return nil, fmt.Errorf("annotation %s does not parse: %w", AnnotationBrowserUnattendedMarkedBy, err)
	}
	if marks == nil {
		marks = map[string]BrowserUnattendedMark{}
	}
	return marks, nil
}

// EncodeBrowserUnattendedMarks renders marks as the annotation value. Object
// keys are sorted by encoding/json, so the same marks always encode to the same
// bytes. An empty map encodes to "", which a caller treats as "remove the
// annotation".
func EncodeBrowserUnattendedMarks(marks map[string]BrowserUnattendedMark) (string, error) {
	if len(marks) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(marks)
	if err != nil {
		return "", fmt.Errorf("encode unattended marks: %w", err)
	}
	return string(raw), nil
}

// BrowserUnattendedSiteMark is one unattended site on a resolved browser
// toolbox and who marked it, carried to the runner on the session's status so
// the grant's audit record can name them.
type BrowserUnattendedSiteMark struct {
	// Host is the site, as spec.access.sites names it.
	Host string `json:"host"`
	// MarkedBy is the requester who marked it unattended, or empty when not
	// recorded.
	// +optional
	MarkedBy string `json:"markedBy,omitempty"`
	// MarkedByKind classifies MarkedBy: user, serviceaccount or system. Empty
	// when not recorded.
	// +optional
	MarkedByKind string `json:"markedByKind,omitempty"`
}

// UnattendedSiteMarks returns, sorted by host, one entry per site the spec
// declares unattended, with whoever the annotation records as having marked
// it. A site the annotation has no record for (or an annotation that does not
// parse) gets an entry with no MarkedBy, which reads as not recorded.
func UnattendedSiteMarks(spec BrowserToolboxSpec, annotations map[string]string) []BrowserUnattendedSiteMark {
	marks, err := ParseBrowserUnattendedMarks(annotations)
	if err != nil {
		marks = map[string]BrowserUnattendedMark{}
	}
	var out []BrowserUnattendedSiteMark
	for _, site := range spec.Access.Sites {
		if !site.Unattended {
			continue
		}
		entry := BrowserUnattendedSiteMark{Host: site.Host}
		if m, ok := marks[site.Host]; ok && m.By != "" {
			entry.MarkedBy, entry.MarkedByKind = m.By, m.Kind
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}
