package v1alpha1

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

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
// keeps within the limit: NewClassSessionName for a session started directly
// (`oap chat`, `oap agent run`, the browser), SubagentRequestGenerateName for
// delegated children, the fork/continuation/takeover names in channelsd, and
// the channel-minted root names.
//
// The rules judge a name at CREATION only (each is skipped when there is an
// oldSelf). A session admitted before the rules existed keeps its name, and
// the writes that let it finish and be deleted (status, labels, the finalizer
// coming off) are updates: a rule that ran on those too would leave such a
// session unable to be changed, and stuck terminating once deleted.
const AgentSessionNameMaxLength = 63

// SessionChannelNameSuffix is appended to a session's name to name the Channel
// created alongside it when a person starts the session directly (`oap chat`,
// the browser). That Channel's name is stamped on the session as
// LabelChannelName, a label value, so the session's own name has to leave
// room for the suffix.
const SessionChannelNameSuffix = "-chan"

const (
	// classSessionRandomLen is how many random hex characters end a name from
	// NewClassSessionName.
	classSessionRandomLen = 8
	// classSessionClassMaxLen is how much of the class name fits in a name
	// from NewClassSessionName while leaving room for the random suffix and
	// for SessionChannelNameSuffix on the Channel derived from the result:
	// 63 - len("-chan") - len("-") - 8 = 49.
	classSessionClassMaxLen = AgentSessionNameMaxLength - len(SessionChannelNameSuffix) - len("-") -
		classSessionRandomLen
)

// NewClassSessionName returns a name for a new session of agentClass that is
// started directly rather than minted by a channel: "<class>-<8 hex>", the hex
// drawn at random on each call.
//
// An AgentClass may be named with up to 253 bytes and with dots; a session may
// not (AgentSessionNameMaxLength). So the class's name is included whole only
// while it fits, 49 bytes, and beyond that as a readable prefix plus a hash of
// the whole name (boundedname.Shorten), and its dots become dashes. For every
// class name that could be used before, the result has the same shape as
// before. The session's spec.class, not its name, is what says which class it
// runs.
func NewClassSessionName(agentClass string) string {
	var random [classSessionRandomLen / 2]byte
	if _, err := rand.Read(random[:]); err != nil {
		// crypto/rand.Read does not fail in practice; if it does, the process
		// is unrecoverable and panicking is the honest answer.
		panic("v1alpha1.NewClassSessionName: crypto/rand.Read failed: " + err.Error())
	}
	return classSessionPrefix(agentClass) + hex.EncodeToString(random[:])
}

// classSessionPrefix is everything in a NewClassSessionName result but the
// random characters: a pure function of the class name.
func classSessionPrefix(agentClass string) string {
	class := boundedname.Shorten(agentClass, classSessionClassMaxLen)
	return strings.ReplaceAll(class, ".", "-") + "-"
}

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
