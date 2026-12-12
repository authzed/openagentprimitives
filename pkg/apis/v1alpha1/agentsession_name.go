package v1alpha1

import (
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

// AgentSessionNameMaxLength is the longest name a NEW AgentSession may have,
// and with the no-dots rule beside it on the type it makes the name a DNS
// label.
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
// It is tighter than those 63 bytes because the session's workspace reconcile
// Jobs are named "ws-sync-<session>" and "ws-apply-<session>"
// (WorkspaceSyncJobNamePrefix, WorkspaceApplyJobNamePrefix), and a Job's name
// is a label value too (the Job controller stamps it on the Job's pods). The
// limit leaves room for the longer prefix, so both Job names are always the
// plain concatenation. They are not shortened to fit instead: a shortened
// name is a prefix and a hash, which is itself a name some other, shorter
// session could be given, and the session Role and the workspacejob webhook
// would then let that session's runner delete and replace this one's Job.
//
// The CRD refuses a longer name at admission (the XValidation rules on
// AgentSession; TestAgentSessionNameRuleMatchesTheLimit holds the number there
// to this one), and every place the platform composes a session name itself
// keeps within the limit: NewClassSessionName for a session started directly
// (`oap chat`, `oap agent run`, the browser), SubagentRequestGenerateName for
// delegated children, the fork/continuation/takeover names in channelsd, the
// channel-minted root names, and goal runs.
//
// The rules judge a name at CREATION only (each is skipped when there is an
// oldSelf). A session admitted before the rules existed, or while the limit
// was 63, keeps its name, and the writes that let it finish and be deleted
// (status, labels, the finalizer coming off) are updates: a rule that ran on
// those too would leave such a session unable to be changed, and stuck
// terminating once deleted. Such a session simply cannot run a workspace
// sync or apply, and the tool says so.
const AgentSessionNameMaxLength = jobNameMaxLength - max(len(WorkspaceSyncJobNamePrefix), len(WorkspaceApplyJobNamePrefix))

// jobNameMaxLength is the longest name a Job may be created with: the Job
// controller copies the name onto the Job's pods as a label value.
const jobNameMaxLength = boundedname.LabelValueMaxLength

// WorkspaceSyncJobNamePrefix and WorkspaceApplyJobNamePrefix start the names of
// a session's two workspace reconcile Jobs; the session's name is the rest.
// They are here, beside the limit they set, rather than in the workspace
// package that builds the names, so the API types stay free of the packages
// that use them.
const (
	WorkspaceSyncJobNamePrefix  = "ws-sync-"
	WorkspaceApplyJobNamePrefix = "ws-apply-"
)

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
	// from NewClassSessionName while leaving room for the random suffix: 54 -
	// len("-") - 8 = 45. The Channel derived from the result adds
	// SessionChannelNameSuffix and is stamped on the session as a label value,
	// so the class's share is also held under 63 - len("-chan") - len("-") - 8
	// = 49; the session limit is the tighter of the two today.
	classSessionClassMaxLen = min(
		AgentSessionNameMaxLength-len("-")-classSessionRandomLen,
		boundedname.LabelValueMaxLength-len(SessionChannelNameSuffix)-len("-")-classSessionRandomLen,
	)
)

// NewClassSessionName returns a name for a new session of agentClass that is
// started directly rather than minted by a channel: "<class>-<8 hex>", the hex
// drawn at random on each call.
//
// An AgentClass may be named with up to 253 bytes and with dots; a session may
// not (AgentSessionNameMaxLength). So the class's name is included whole only
// while it fits, 45 bytes, and beyond that as a readable prefix plus a hash of
// the whole name (boundedname.Shorten), and its dots become dashes. A class
// name of 45 bytes or fewer gives the same shape as before; one of 46 to 49
// bytes, which used to be included whole, is now shortened so the session fits
// the 54-byte limit. The session's spec.class, not its name, is what says
// which class it runs.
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
	// stamped on the child as LabelChannelName, so it must fit a label value
	// (63 bytes). It is always "<request>-inbox", never shortened: for a
	// request the delegate tool names today that is the length of the child's
	// name, at most 54; for a request named by an older runner it can reach
	// 63, while the child's own name is shortened to 54 (DelegatedChildName).
	DelegatedInboxNameSuffix = "-inbox"

	// subagentRequestNamePrefix starts every delegation's SubagentRequest name.
	subagentRequestNamePrefix = "subreq-"
	// generatedNameSuffixLen is how many random characters the API server
	// appends to a generateName.
	generatedNameSuffixLen = 5
	// delegationParentMaxLen is how much of the parent session's name fits in
	// a SubagentRequest's generateName while leaving room for the random
	// suffix and for the longer of the two suffixes derived from the result:
	// 54 - len("subreq-") - len("-") - 5 - len("-child") = 35.
	delegationParentMaxLen = AgentSessionNameMaxLength - len(subagentRequestNamePrefix) - len("-") -
		generatedNameSuffixLen - len(DelegatedChildNameSuffix)
)

// SubagentRequestGenerateName is the metadata.generateName for the
// SubagentRequest a session named parentSession creates when it delegates:
// "subreq-<parent>-", to which the API server appends five random characters.
//
// The request's name is not the end of the chain. The child AgentSession is
// "<request>-child" and its inbox Channel "<request>-inbox", both of which
// must fit AgentSessionNameMaxLength (the child is a session; the inbox is
// stamped on it as a label value). So the parent's name is included whole
// only while it leaves that room, 35 bytes, and beyond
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

// DelegatedChildName is the name of the child AgentSession a SubagentRequest
// named request creates: "<request>-child".
//
// A request named through SubagentRequestGenerateName always leaves room, and
// its child's name is exactly that concatenation. A request named before the
// session-name limit was lowered to 54 (by a runner still on an older release
// when the CRD was upgraded) can be up to 57 bytes, which would put its child
// past the limit and have the create refused. Such a request's name is
// shortened first (boundedname.Shorten, a readable prefix plus a hash of the
// whole name), so the delegation still runs. The result is a pure function of
// the request's name, so every reconcile of the request computes the same
// child; the request's status.childRef and the child's controller owner
// reference are what tie the two together afterwards, never the name.
//
// A shortened name is not unique to one request: it is itself the plain child
// name of some shorter request (a prefix and a hash is a valid request name).
// So the name alone never makes a session a request's child. The
// SubagentRequest controller adopts an existing session under this name only
// when the request is its controller owner, and refuses the request otherwise.
func DelegatedChildName(request string) string {
	return boundedname.Shorten(request, AgentSessionNameMaxLength-len(DelegatedChildNameSuffix)) + DelegatedChildNameSuffix
}

// RestartChildSuffixLen is the length of the suffix a restart, continuation or
// takeover child's name puts after its parent's: "-fk", "-ic" or "-tk" plus 6
// hex characters.
const RestartChildSuffixLen = 9

// restartChildSuffix matches that suffix at the end of a child's name.
var restartChildSuffix = regexp.MustCompile(`-(fk|ic|tk)[0-9a-f]{6}$`)

// RestartChildName is the name of a restart, continuation or takeover child of
// the session named parent: the parent's name, shortened when it would not
// leave room (boundedname.Shorten), then suffix (RestartChildSuffixLen bytes).
// A parent of 45 bytes or fewer is carried whole. It is the one composer for
// these names: channelsd uses it to write the restart marker, and the operator
// uses it to read a marker an older channelsd wrote (RestartChildNameFromMarker).
func RestartChildName(parent, suffix string) string {
	return boundedname.Shorten(parent, AgentSessionNameMaxLength-len(suffix)) + suffix
}

// legacyAgentSessionNameMaxLength is the session-name limit before it was
// lowered to make room for the workspace Job prefixes. Names composed under it
// can still arrive from a component on an older release during an upgrade.
const legacyAgentSessionNameMaxLength = boundedname.LabelValueMaxLength

// RestartChildNameFromMarker is the name the operator gives the child for a
// restart marker on the session named parent whose target is target.
//
// A target that fits AgentSessionNameMaxLength is used exactly as written, so
// every marker a current channelsd writes is unchanged. A longer one was
// written by a channelsd on an older release, which carried a parent of up to
// 54 bytes whole; created as written, the child would be refused and the
// marker retried forever. When the target is exactly what that older composer
// made from this parent, the child is named as the current composer
// (RestartChildName) names it for the same marker: the same suffix, which
// hashes only the marker's own inputs, after the parent shortened to fit. Any
// other over-long target is shortened as a whole (boundedname.Shorten).
// Either way the result is a pure function of (parent, target), so every
// reconcile of the marker computes the same child.
func RestartChildNameFromMarker(parent, target string) string {
	if len(target) <= AgentSessionNameMaxLength {
		return target
	}
	if loc := restartChildSuffix.FindStringIndex(target); loc != nil {
		suffix := target[loc[0]:]
		legacyParentPart := boundedname.Shorten(parent, legacyAgentSessionNameMaxLength-RestartChildSuffixLen)
		if target == legacyParentPart+suffix {
			return RestartChildName(parent, suffix)
		}
	}
	return boundedname.Shorten(target, AgentSessionNameMaxLength)
}
