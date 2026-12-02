package v1alpha1

import "github.com/authzed/openagentprimitives/pkg/x/boundedname"

// AgentSessionNameMaxLength is the longest name an AgentSession may have, and
// with the no-dots rule beside it on the type it makes the name a DNS label.
//
// The API server would accept 253 bytes and dots, but a session's name does
// not stay on the session. It is stamped as a label VALUE (63 bytes at most)
// on the runner pod, the sidecar pods, the workspace claims, the
// NetworkPolicies that select those pods, the bundle sessions and the
// delegated children, and several readers take that label value back AS the
// session's name, so it cannot be shortened there. It is also one token of the
// session's NATS subjects and part of its SpiceDB object id, neither of which
// admits a dot. A session named past either rule was accepted and then never
// ran: its pods were refused one reconcile after another.
//
// The CRD refuses such a name at admission instead (the XValidation rules on
// AgentSession), and every place the platform composes a session name itself
// keeps within the limit: SubagentRequestGenerateName for delegated children,
// the fork/continuation/takeover names in channelsd, and the channel-minted
// root names.
const AgentSessionNameMaxLength = 63

const (
	// DelegatedChildNameSuffix is appended to a SubagentRequest's name to name
	// the child AgentSession it creates.
	DelegatedChildNameSuffix = "-child"
	// DelegatedInboxNameSuffix is appended to a SubagentRequest's name to name
	// the `agent` Channel a conversational child talks over. That name is also
	// stamped on the child as LabelChannelName, so it is bound by the same 63
	// bytes as the child's own name.
	DelegatedInboxNameSuffix = "-inbox"

	// subagentRequestNamePrefix starts every delegation's SubagentRequest name.
	subagentRequestNamePrefix = "subreq-"
	// generatedNameSuffixLen is how many random characters the API server
	// appends to a generateName.
	generatedNameSuffixLen = 5
	// delegationParentMaxLen is how much of the parent session's name fits in
	// a SubagentRequest's generateName while leaving room for the random
	// suffix and for the longer of the two suffixes derived from the result:
	// 63 - len("subreq-") - len("-") - 5 - len("-child") = 44.
	delegationParentMaxLen = AgentSessionNameMaxLength - len(subagentRequestNamePrefix) - len("-") -
		generatedNameSuffixLen - len(DelegatedChildNameSuffix)
)

// SubagentRequestGenerateName is the metadata.generateName for the
// SubagentRequest a session named parentSession creates when it delegates:
// "subreq-<parent>-", to which the API server appends five random characters.
//
// The request's name is not the end of the chain. The child AgentSession is
// "<request>-child" and its inbox Channel "<request>-inbox", both of which
// must fit 63 bytes (AgentSessionNameMaxLength; a label value). So the parent's
// name is included whole only while it leaves that room, 44 bytes, and beyond
// that as a readable prefix plus a hash of the whole name
// (boundedname.Shorten). Without the bound a child of a 45-byte parent was
// refused at creation, and the API server's own generateName truncation, which
// cuts the prefix with no hash, hid the parent's name anyway.
//
// A child whose name no longer spells out its parent is still tied to it:
// SubagentRequest.spec.parent and the child's AgentSession.spec.parent carry
// the parent's namespace and full name, and the child is owned by the request.
func SubagentRequestGenerateName(parentSession string) string {
	return subagentRequestNamePrefix + boundedname.Shorten(parentSession, delegationParentMaxLen) + "-"
}
