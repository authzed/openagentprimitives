package authz

// The three questions below are the parts of "what happens when this check is
// denied" that a Permission's DECLARATION answers by itself. The runner's
// tool-call hook (pkg/authz/hooks.ToolCallAuthz) asks them at dispatch, with
// the check's Result in hand; the AgentClass controller asks them at admission,
// with no Result at all, to decide whether a class can reach an approval nobody
// could be routed. They are methods here so the two ask the same code rather
// than two readings of it.
//
// What they deliberately leave out is everything only a live call knows: an
// allowed check, a call that named no resource, a slot precondition, a
// dependency-pin drift escalation. Those stay in the hook.

// DenialAsks reports whether a denied check of p pauses for a human instead of
// being handed back to the agent as a tool result.
//
// An external tool asks on every call. A readonly or readwrite tool asks only
// when it declares a check, since that is what an approver would be granting.
// Stateless and passthrough tools never ask.
func (p Permission) DenialAsks() bool {
	switch p.StateImpact {
	case External:
		return true
	case Readonly, Readwrite:
		return p.Check != nil
	}
	return false
}

// PermissiveProceeds reports whether toolCalls.mode permissive lets a denied
// call of p through without asking anyone.
//
// override is the EnforceOverride in force for the call: the Result's at
// dispatch, DeclaredEnforceOverride at admission. An external tool is never
// let through, and neither is a denial stamped EnforceAlways.
func (p Permission) PermissiveProceeds(override EnforceMode) bool {
	return p.StateImpact != External && override != EnforceAlways
}

// DeclaredEnforceOverride returns the EnforceOverride p's own check demands:
// EnforceAlways when the check is marked enforceMode always, and empty
// otherwise.
//
// It is the declared half only. A Result can also be stamped EnforceAlways at
// run time, by a slot precondition that explains the denial.
func (p Permission) DeclaredEnforceOverride() EnforceMode {
	if p.Check != nil && p.Check.EnforceMode == EnforceAlways {
		return EnforceAlways
	}
	return ""
}
