package tool

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// OwnedBySession returns true iff refs carry exactly one AgentSession owner
// (v1alpha1.SoleAgentSessionOwner) and it is the calling AgentSession by
// Name+UID.
//
// UID is the cross-rebirth guard: a deleted+recreated session with the same
// name has a different UID and so cannot resurrect another session's objects.
//
// Exactly one, not "any match": a runner writes its objects' ownerReferences
// itself, so an object naming two sessions could have been made by either of
// them. Matching any ref would let a runner append a sibling as a second owner
// and have the sibling count the object as its own (deliver it, await it, or
// satisfy its artifact-delivered completion with it). An object with two
// AgentSession owners belongs to neither.
//
// One home, because it is one question asked on several object kinds by several
// callers — respond_to_user validating an attachment, artifact_prepare
// resolving a parent revision, request_credential_update reattaching to its own
// pending request, and the artifact-delivered completion requirement listing
// what this session rendered. Four spellings of "is this mine?" is how one of
// them ends up accepting another session's object.
func OwnedBySession(refs []metav1.OwnerReference, sess *SessionContext) bool {
	if sess == nil {
		return false
	}
	owner, ok := spiceboxv1alpha1.SoleAgentSessionOwner(refs)
	return ok && owner.Name == sess.Name && owner.UID == sess.AgentSessionUID
}
