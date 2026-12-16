package v1alpha1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SoleAgentSessionOwner returns the one AgentSession ownerReference in refs.
//
// ok is false when refs carry no AgentSession owner, when they carry more than
// one, or when the one they carry is not in this API group. AgentSession refs
// are counted by Kind across EVERY apiVersion, so a second ref spelled in a
// foreign group still makes the set ambiguous instead of being skipped.
//
// It is the single answer to "which session does this object belong to?" for
// objects a session runner creates with ownerReferences it chose itself. An
// object with two AgentSession owners belongs to neither: taking the first
// match lets a runner append a sibling session and have that sibling treat
// the object as its own, so every "is this mine?" check goes through here
// rather than scanning refs for a match.
func SoleAgentSessionOwner(refs []metav1.OwnerReference) (metav1.OwnerReference, bool) {
	var found metav1.OwnerReference
	n := 0
	for _, r := range refs {
		if r.Kind == "AgentSession" {
			found = r
			n++
		}
	}
	if n != 1 || !strings.HasPrefix(found.APIVersion, SchemeBuilder.GroupVersion.Group+"/") {
		return metav1.OwnerReference{}, false
	}
	return found, true
}
