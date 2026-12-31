// Roster validation. Because rosters are STATIC declarations on AgentClass, the
// whole delegation graph is knowable before anything runs — so a cycle is an
// admission error rather than a runtime loop. That matters: runtime depth
// counters are the industry-standard bound and they demonstrably do not hold.
package agentclass

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// ValidateRoster walks the delegation graph rooted at root, refusing cycles and
// any path longer than maxDepth edges. rosters maps an AgentClass name to its
// declared subagents; a name absent from the map is an unknown class.
//
// Pure: no client, no context. The caller gathers the rosters.
func ValidateRoster(root string, rosters map[string][]string, maxDepth int) error {
	// onPath is the current DFS stack (cycle detection); done memoizes fully
	// explored nodes so a diamond is visited once, not exponentially.
	onPath := map[string]bool{}
	done := map[string]bool{}

	var walk func(name string, depth int, path []string) error
	walk = func(name string, depth int, path []string) error {
		if onPath[name] {
			return fmt.Errorf("delegation cycle: %v -> %s", path, name)
		}
		if done[name] {
			return nil
		}
		if depth > maxDepth {
			return fmt.Errorf("delegation path %v exceeds the maximum delegation depth of %d", append(path, name), maxDepth)
		}
		members, ok := rosters[name]
		if !ok {
			// The path, like the cycle and depth errors beside it: a member a
			// selector matched is named nowhere in the root's spec, so the
			// missing name alone does not say which member pulled it in.
			return fmt.Errorf("subagent %q is not an AgentClass in this namespace (delegation path %v)", name, append(path, name))
		}
		onPath[name] = true
		for _, m := range members {
			if err := walk(m, depth+1, append(path, name)); err != nil {
				return err
			}
		}
		onPath[name] = false
		done[name] = true
		return nil
	}
	return walk(root, 0, nil)
}

// subagentsCapabilityCapabilityName is the capability key
// pkg/agent/tool/meta/capability's subagentsCapability registers itself
// under ("subagents") — duplicated here as a literal rather than imported,
// the same wire-shape boundary this package already keeps from
// pkg/agent/tool/meta/capability elsewhere (this package validates the
// SHAPE of spec.capabilities' keys, not their runtime behavior).
const subagentsCapabilityName = "subagents"

// subagentsCapabilityProblem reports (reason, message) for
// AgentClassConditionSubagentsCapabilityGranted, or ("","") when there is
// nothing to warn about: spec.subagents is empty (nothing to delegate to),
// or spec.capabilities already carries a "subagents" entry (whatever its
// {enabled} value — an author who explicitly set it, even to false, made a
// deliberate choice this check has no opinion about; only the OMITTED case
// warns). Pure — safe to call from Reconcile.
func subagentsCapabilityProblem(ac *spiceboxv1alpha1.AgentClass) (reason, message string) {
	if !ac.Spec.DelegatesAtAll() {
		return "", ""
	}
	if _, ok := ac.Spec.Capabilities[subagentsCapabilityName]; ok {
		return "", ""
	}
	return spiceboxv1alpha1.ReasonSubagentsCapabilityMissing, fmt.Sprintf(
		"spec.subagents or spec.subagentSelector declares agents to delegate to, but spec.capabilities has no %q entry — "+
			"without it, the delegate tool is never offered and this class can never actually hand work to anyone on its roster",
		subagentsCapabilityName)
}

// subagentSelectorProblem reports (reason, message) for
// AgentClassConditionSubagentSelectorEffective, or ("","") when there is
// nothing to warn about: the class declares no selector, or settings do not
// require digest-pinned delegation. Under that requirement a selector reaches
// nobody, because a match carries no pin, and the class is otherwise fully
// valid with nothing saying so. Pure — safe to call from Reconcile.
func subagentSelectorProblem(ac *spiceboxv1alpha1.AgentClass, requirePins bool) (reason, message string) {
	if ac.Spec.SubagentSelector == nil || !requirePins {
		return "", ""
	}
	return spiceboxv1alpha1.ReasonSubagentSelectorPinsRequired,
		"settings require digest-pinned delegation, and a class matched by spec.subagentSelector carries no pin — " +
			"the selector reaches no one until that requirement is lifted; name a class with a pin in spec.subagents to delegate to it"
}

// maxSubagentsNamedPerPinProblem bounds how many members subagentsPinnedProblem
// spells out for each kind of problem. A roster has no size limit, and a
// condition message is read in one line of CLI output.
const maxSubagentsNamedPerPinProblem = 5

// subagentPinProblems says, for each way the digest pin check refuses a class
// named in spec.subagents, how the SubagentsPinned condition reports it, in the
// order the message lists them. reason is the condition Reason when it is the
// only kind present; label is how the message introduces its members; remedy
// is what fixes them. Where the SubagentRequest controller's denial for the
// same refusal names a fix — for an unrecorded class, and for a pin-required
// member reached only through spec.subagentSelector — the remedy agrees with
// it; the other denials say only what is wrong, and the remedy here is the
// one place the fix is spelled out. Each kind gets its own remedy because the
// fixes differ: an unrecorded class has no install digest to copy into a pin,
// and a mismatch can be fixed from either end.
//
// One row per spiceboxv1alpha1.SubagentPinRefusal, which a test holds this to.
// A missing class has a row for that reason only: ValidateRoster has already
// marked the class invalid before the condition is computed.
var subagentPinProblems = []struct {
	refusal spiceboxv1alpha1.SubagentPinRefusal
	reason  string
	label   string
	remedy  string
}{
	{spiceboxv1alpha1.SubagentPinRefusalRequired, spiceboxv1alpha1.ReasonSubagentsUnpinned,
		"no pin, which settings require", "pin each as name@sha256:<digest>"},
	{spiceboxv1alpha1.SubagentPinRefusalConflict, spiceboxv1alpha1.ReasonSubagentPinsConflicting,
		"conflicting pins", "keep a single pin for each"},
	{spiceboxv1alpha1.SubagentPinRefusalClassMissing, spiceboxv1alpha1.ReasonSubagentPinsRefused,
		"pinned class does not exist", "create the class, or drop the entry"},
	{spiceboxv1alpha1.SubagentPinRefusalUnrecorded, spiceboxv1alpha1.ReasonSubagentDigestsUnrecorded,
		"pinned, but no install digest is recorded to check it against", "install each from a bundle with oap agent install, or drop the pin"},
	{spiceboxv1alpha1.SubagentPinRefusalMismatch, spiceboxv1alpha1.ReasonSubagentDigestsMismatched,
		"installed digest does not match the pin", "reinstall each from the pinned bundle, or change the pin to the installed digest"},
}

// namedSubagentPinVerdicts asks the digest pin check about every class named
// in ac's spec.subagents and returns the answer per name. It is the same
// CheckSubagentPin the SubagentRequest controller enforces at delegation;
// lookup finds a named class (nil when it does not exist). The reconciler
// passes classesByName over the namespace list the roster block already
// holds, so it costs no read of its own.
//
// A lookup error is returned with the member named, never folded into a zero
// verdict: that would read as "not refused" and silently clear the warning
// and every mark on status.
func namedSubagentPinVerdicts(ac *spiceboxv1alpha1.AgentClass, lookup func(name string) (*spiceboxv1alpha1.AgentClass, error), requirePins bool) (map[string]spiceboxv1alpha1.SubagentPinVerdict, error) {
	names := ac.Spec.RosterNames()
	if len(names) == 0 {
		return nil, nil
	}
	out := make(map[string]spiceboxv1alpha1.SubagentPinVerdict, len(names))
	for _, name := range names {
		v, err := ac.Spec.CheckSubagentPin(name, requirePins, func() (*spiceboxv1alpha1.AgentClass, error) {
			return lookup(name)
		})
		if err != nil {
			return nil, fmt.Errorf("check digest pin for subagent %q: %w", name, err)
		}
		out[name] = v
	}
	return out, nil
}

// classesByName is a namedSubagentPinVerdicts lookup over a namespace's
// AgentClass list. It cannot fail: a name absent from the list is a class
// that does not exist.
func classesByName(classes []spiceboxv1alpha1.AgentClass) func(name string) (*spiceboxv1alpha1.AgentClass, error) {
	byName := make(map[string]*spiceboxv1alpha1.AgentClass, len(classes))
	for i := range classes {
		byName[classes[i].Name] = &classes[i]
	}
	return func(name string) (*spiceboxv1alpha1.AgentClass, error) { return byName[name], nil }
}

// subagentsPinnedProblem reports (reason, message, names) for
// AgentClassConditionSubagentsPinned from namedSubagentPinVerdicts' answers,
// or ("", "", nil) when the digest pin check would refuse no class named in
// spec.subagents. Such a member is refused on every delegation, and nothing
// about the class said so.
//
// The reason is the single kind of problem present, or
// ReasonSubagentPinsRefused when there are several. The message groups the
// members by kind, each group sorted so the text is the same on every
// reconcile and followed by the fix for that kind, and names at most maxSubagentsNamedPerPinProblem per group. names
// is every refused member, sorted, for the log line. Pure — safe to call from
// Reconcile.
func subagentsPinnedProblem(verdicts map[string]spiceboxv1alpha1.SubagentPinVerdict) (reason, message string, names []string) {
	byRefusal := map[spiceboxv1alpha1.SubagentPinRefusal][]string{}
	for name, v := range verdicts {
		if v.Refused() {
			byRefusal[v.Refusal] = append(byRefusal[v.Refusal], name)
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", "", nil
	}
	slices.Sort(names)
	var groups []string
	for _, p := range subagentPinProblems {
		members := byRefusal[p.refusal]
		if len(members) == 0 {
			continue
		}
		slices.Sort(members)
		more := ""
		if len(members) > maxSubagentsNamedPerPinProblem {
			more = fmt.Sprintf(" and %d more", len(members)-maxSubagentsNamedPerPinProblem)
			members = members[:maxSubagentsNamedPerPinProblem]
		}
		groups = append(groups, fmt.Sprintf("%s: %s%s (%s)", p.label, strings.Join(members, ", "), more, p.remedy))
		reason = p.reason
	}
	if len(groups) > 1 {
		reason = spiceboxv1alpha1.ReasonSubagentPinsRefused
	}
	return reason, fmt.Sprintf("the digest pin check refuses every delegation to %d of the classes spec.subagents names — %s",
		len(names), strings.Join(groups, "; ")), names
}

// validateSubagentModes checks spec.subagentModes against spec.subagents,
// returning a (reason, message) pair to hand setInvalid, or ("", "") when the
// declaration is sound.
//
// Two mistakes are refused rather than ignored, because each produces a class
// whose YAML claims a delegation mode the class does not actually have:
//
//   - a key naming a class that is not on the roster. The entry can never be
//     consulted — PermittedSubagentModes only answers for roster members — so
//     leaving it would read as a granted mode that silently never applies.
//   - a value that is not one of the three modes. Same shape: a misspelled
//     "chatt" widens nothing, and nothing in the manifest says so.
//
// Whether the roster's own members EXIST is not asked here; ValidateRoster
// above already refuses a roster naming a class that does not. This only asks
// whether the modes map lines up with the roster beside it.
func validateSubagentModes(ac *spiceboxv1alpha1.AgentClass) (string, string) {
	if len(ac.Spec.SubagentModes) == 0 {
		return "", ""
	}
	roster := ac.Spec.RosterNames()
	// Sorted rather than ranged over directly: Go randomizes map iteration
	// order, so an unsorted walk would pick a different offender to report on
	// each pass when a class has several, rewriting the status condition every
	// reconcile.
	for _, name := range slices.Sorted(maps.Keys(ac.Spec.SubagentModes)) {
		if !slices.Contains(roster, name) {
			return spiceboxv1alpha1.ReasonRosterInvalid,
				fmt.Sprintf("spec.subagentModes names %q, which is not in spec.subagents; a mode declared for a class that is not on the roster can never take effect", name)
		}
		for _, m := range ac.Spec.SubagentModes[name] {
			if !spiceboxv1alpha1.IsSubagentMode(m) {
				return spiceboxv1alpha1.ReasonRosterInvalid,
					fmt.Sprintf("spec.subagentModes[%q] declares %q, which is not a delegation mode; valid modes are %v",
						name, m, spiceboxv1alpha1.SubagentModesAll())
			}
		}
	}
	return "", ""
}

// validateSubagentSelector refuses a selector that cannot be used: empty (it
// would match every class, which is not a roster), malformed, or declaring a
// mode that is not one. Same posture as validateSubagentModes: a manifest that
// claims a delegation surface the class does not actually have is refused
// rather than silently narrowed.
func validateSubagentSelector(ac *spiceboxv1alpha1.AgentClass) (string, string) {
	sel := ac.Spec.SubagentSelector
	if sel == nil {
		return "", ""
	}
	if _, err := sel.Compile(); err != nil {
		return spiceboxv1alpha1.ReasonRosterInvalid, err.Error()
	}
	for _, m := range sel.Modes {
		if !spiceboxv1alpha1.IsSubagentMode(m) {
			return spiceboxv1alpha1.ReasonRosterInvalid,
				fmt.Sprintf("spec.subagentSelector.modes declares %q, which is not a delegation mode; valid modes are %v",
					m, spiceboxv1alpha1.SubagentModesAll())
		}
	}
	return "", ""
}

// resolveSubagents builds status.resolvedSubagents: every member of roster
// that exists in classes and can be delegated to, with its presentation and the
// modes ac may use with it, sorted by name. A member missing from classes is
// skipped (ValidateRoster already refused the class if a NAMED member is
// missing); an ask/dynamic member is skipped because delegation to it is always
// refused, and listing it would invite the agent to try.
//
// requirePins is the resolved RequireSubagentDigestPins setting. Under it a
// member reached only through the selector is skipped for that same reason: a
// match carries no digest pin, so every delegation to it is refused. A NAMED
// member is listed whether or not it is pinned, as it always was.
//
// pinVerdicts is namedSubagentPinVerdicts' answer for ac. A named member the
// digest pin check refuses is still listed, with the refusal on its entry, so
// the agent's instructions can say it is unavailable and why.
func resolveSubagents(ac *spiceboxv1alpha1.AgentClass, roster []string, classes []spiceboxv1alpha1.AgentClass, requirePins bool, pinVerdicts map[string]spiceboxv1alpha1.SubagentPinVerdict) ([]spiceboxv1alpha1.ResolvedSubagent, error) {
	byName := make(map[string]*spiceboxv1alpha1.AgentClass, len(classes))
	for i := range classes {
		byName[classes[i].Name] = &classes[i]
	}
	named := ac.Spec.RosterNames()
	var out []spiceboxv1alpha1.ResolvedSubagent
	for _, name := range roster {
		child, ok := byName[name]
		if !ok {
			continue
		}
		if child.Spec.IdentityMode == spiceboxv1alpha1.IdentityModeAsk || child.Spec.IdentityMode == spiceboxv1alpha1.IdentityModeDynamic {
			continue
		}
		selected, err := ac.SelectsSubagent(child)
		if err != nil {
			return nil, err
		}
		if requirePins && !slices.Contains(named, name) {
			continue
		}
		out = append(out, spiceboxv1alpha1.ResolvedSubagent{
			Name:        name,
			DisplayName: child.Spec.DisplayName,
			Description: child.Spec.Description,
			Modes:       ac.PermittedSubagentModesFor(name, selected),
			Refusal:     pinVerdicts[name].Refusal,
		})
	}
	slices.SortFunc(out, func(a, b spiceboxv1alpha1.ResolvedSubagent) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
