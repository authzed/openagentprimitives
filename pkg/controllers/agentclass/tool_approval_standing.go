package agentclass

import (
	"fmt"
	"strings"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	toolspec "github.com/authzed/openagentprimitives/pkg/tools/toolspec/spec"
)

// validateToolApprovalStandings refuses a class in which a tool's approval
// could never be raised.
//
// When a tool call's check is denied and the denial asks a human, the runner
// routes the approval by the checked resource type's resolved standing
// (approverSetFor in pkg/agent/runner). A type with no resolved standing has
// no route, so the ask is refused before it is raised and the call fails with
// "declares no standing" — every time, for every requester the check denies.
//
// resolveResourceStandings cannot catch this by itself: it resolves the types
// that appear under spicedbSchema.resources, and a type defined only in rawZed
// never appears there. Such a type composes into the schema and answers checks
// perfectly well, so nothing fails until the first denial, and the class is
// Valid=True throughout. A session with no human requester hits it first: its
// service subject is denied, and every call dead-ends in the approval flow.
//
// The rule is conditional on the denial actually asking — a class is refused
// only for a failure that is certain, never for a standing that is merely
// absent. See denialAsks for how that is decided and what it leaves out.
//
//   - disabled    no check runs, so nothing is ever denied.
//   - permissive  a denied readonly/readwrite call proceeds without asking; an
//     external tool still asks on every call, and a check marked enforceMode
//     always is not bypassed.
//   - enforcing   every denial of a readonly/readwrite check asks, and an
//     external tool asks on every call.
//
// It is also conditional on the call being one the class can MAKE. Refusing a
// class stops its sessions, so a check nothing can reach must not count: see
// permissionSources for which checks are reachable.
//
// It proves only the STRUCTURAL dead end. It does not claim any requester will
// be denied — that is a fact about the datastore — only that one who is has no
// path forward. For an external tool, which asks whatever the check says, that
// is every call.
func validateToolApprovalStandings(
	mode string,
	standings []spiceboxv1alpha1.ResolvedResourceStanding,
	mcpServers []spiceboxv1alpha1.MCPServer,
	toolspecs []spiceboxv1alpha1.SpiceboxToolspec,
	toolkits []spiceboxv1alpha1.SpiceboxToolkit,
	sidecarToolboxes []spiceboxv1alpha1.SidecarToolbox,
) (reason, msg string) {
	if mode == toolAuthModeDisabled {
		return "", ""
	}
	declared := make(map[string]struct{}, len(standings))
	for _, st := range standings {
		declared[st.ResourceType] = struct{}{}
	}
	for _, src := range permissionSources(mcpServers, toolspecs, toolkits, sidecarToolboxes) {
		perm := src.permission
		if perm.Check == nil || !denialAsks(mode, perm) {
			continue
		}
		if _, ok := declared[perm.Check.ResourceType]; ok {
			continue
		}
		return spiceboxv1alpha1.ReasonToolApprovalUnroutable,
			fmt.Sprintf(
				"%s checks resource type %q, which resolves to no standing, so an approval for "+
					"it can never be raised and a denied call fails outright. A standing is declared on "+
					"a spicedbSchema.resources entry; a type defined only in rawZed has none. Declare %q "+
					"under spicedbSchema.resources with a standing (%q, or %q with an approverPermission).",
				src.ref, perm.Check.ResourceType, perm.Check.ResourceType,
				spiceboxv1alpha1.StandingSessionOnly, spiceboxv1alpha1.StandingRequired)
	}
	return "", ""
}

// denialAsks reports whether a denied check for perm raises an approval under
// mode, rather than proceeding or going back to the agent as a tool result.
//
// Both halves are the runner's own: authz.Permission.DenialAsks is what
// needsApproval in pkg/authz/hooks/toolcallauthz.go returns for a denial, and
// PermissiveProceeds is the permissive bypass that hook applies. Only the
// inputs differ. The hook holds the check's Result; admission has none, so it
// passes the override the check DECLARES (enforceMode always) and nothing
// else.
//
// That makes this the declared part of the hook, and narrower than the hook in
// two places — both of them asks that exist only for a live call, so neither is
// a failure admission could call certain:
//
//   - a dependency-pin drift in "approve" mode (ForceApproval) asks on every
//     call of the drifted tool, in permissive mode too, whatever its check
//     says;
//   - a slot precondition that explains a denial stamps the result
//     EnforceAlways at run time, which defeats the permissive bypass for a
//     check that declared no such thing.
//
// A class in permissive mode can therefore still reach the dead end through
// either of those, on a check this function calls non-asking.
func denialAsks(mode string, perm authz.Permission) bool {
	if !perm.DenialAsks() {
		return false
	}
	return mode != toolAuthModePermissive || !perm.PermissiveProceeds(perm.DeclaredEnforceOverride())
}

// permissionSource is one permission a call of the class's tools can resolve
// to, with a name for whoever has to fix it.
type permissionSource struct {
	ref        string
	permission authz.Permission
}

// permissionSources flattens every permission a call the class can MAKE
// resolves to.
//
// Walks the same three CR kinds as keyingSources, and differs in ways that keep
// it a separate function: it carries the whole Permission, because whether a
// denial asks depends on stateImpact and not on the check alone; and it keeps
// only what is reachable, because it feeds a refusal.
//
// An MCPServer or SidecarToolbox tool is reachable as declared: a class binds
// the whole server, and nothing on the class narrows which of its tools are
// offered.
//
// A toolkit is reachable only through the toolspecs that bind it, and a
// toolspec's allowSubcommands is a closed list. So for each toolspec, only the
// subcommands toolspec.AllowsSubcommand admits are walked, and walking every
// toolspec rather than every toolkit makes the result the union: a subcommand
// one toolspec excludes and another on the same toolkit allows is still
// reachable.
//
// What makes skipping the rest SAFE is not the dispatch-time validator. The
// validator does refuse an excluded subcommand, and an argv matching no
// subcommand at all, but it runs after the gates — and a gate is where an
// approval is raised. The layer this narrowing relies on is the first of them:
// the runner's undispatchable_call hook (pkg/authz/hooks.UndispatchableCall)
// asks the tool whether the call can be dispatched (tool.CallRefuser,
// implemented by pkg/agent/tool/sandbox.SandboxTool.RefuseCall over the same
// AllowsSubcommand) and refuses an excluded or unmatched call outright, in
// every tool-call mode, before the plan gate or tool-call authorization
// resolves a permission for it. No check runs and nothing is asked. A check
// this walk skips is therefore one no call is ever authorized against. The
// validator remains the backstop behind it.
//
// That holds for a toolkit with a declarative parser, which is every toolkit
// that can run today. RefuseCall stands aside for a toolkit whose parser.kind
// is builtin, because the builtin parser and not the declarative lookup
// decides which subcommand an argv selects; this walk does not, and skips an
// excluded subcommand whatever the toolkit's parser. So for a builtin-parser
// toolkit a skipped check is NOT one no call is authorized against: a class
// could be found valid here and still dead-end on a call to an excluded
// subcommand. No builtin parser is registered, so no call to such a toolkit
// can succeed — the validator fails each one at dispatch — and a class binding
// one is unusable whatever this walk concludes. Registering one requires
// giving the parser abstraction (pkg/tools/toolspec/parser.Parser) a way to
// say which subcommand an argv selects, having RefuseCall use it, and having
// this walk treat a toolkit whose parser cannot say as not narrowed — every
// subcommand reachable — rather than either site comparing the kind string.
// See SandboxTool.RefuseCall.
//
// Per reachable subcommand, a call resolves to one of its argument variants or
// to its fallback — its own permission, or the toolkit-wide default when it
// declares none (SandboxTool.PermissionForCall). The default therefore counts
// only when a reachable subcommand inherits it: the one other way to resolve
// to it, an argv matching no subcommand, is among the calls that hook refuses.
// A toolkit not in toolkits could not be resolved for this class; what gates
// its toolspec is unknown here and is reported where the toolkit is resolved.
//
// Three things can still withhold a tool this walk counts. None of them makes
// the call one the class can never make, so none is a reason to skip the
// check:
//
//   - a settings allowlist that excludes the toolkit or server. That is a fatal
//     settings violation, so no session of the class starts at all.
//   - a drifted MCP manifest pin in "block" mode, which withholds the server's
//     tools until the pin is fixed.
//   - a plan-gate phase or capability gate, which withholds a tool for part of
//     a session.
func permissionSources(
	mcpServers []spiceboxv1alpha1.MCPServer,
	toolspecs []spiceboxv1alpha1.SpiceboxToolspec,
	toolkits []spiceboxv1alpha1.SpiceboxToolkit,
	sidecarToolboxes []spiceboxv1alpha1.SidecarToolbox,
) []permissionSource {
	var out []permissionSource
	for _, srv := range mcpServers {
		for _, tool := range srv.Spec.Tools {
			out = appendPermissions(out, fmt.Sprintf("MCPServer/%s tool/%s", srv.Name, tool.Name),
				tool.Permission, tool.PermissionVariants)
		}
	}

	byName := make(map[string]*spiceboxv1alpha1.SpiceboxToolkit, len(toolkits))
	for i := range toolkits {
		byName[toolkits[i].Name] = &toolkits[i]
	}
	for i := range toolspecs {
		ts := &toolspecs[i]
		tk, ok := byName[ts.Spec.Toolkit.Name]
		if !ok {
			continue
		}
		for _, sub := range tk.Spec.Subcommands {
			// Skipped whatever the toolkit's parser kind. That is sound only
			// for a declarative parser; see the doc comment for the builtin gap.
			if !toolspec.AllowsSubcommand(ts.Spec.AllowSubcommands, sub.Path) {
				continue
			}
			via := fmt.Sprintf("%s (allowed by SpiceboxToolspec/%s)", subcommandLabel(sub.Path), ts.Name)
			fallback, ref := sub.Permission, fmt.Sprintf("SpiceboxToolkit/%s %s", tk.Name, via)
			if fallback == nil {
				fallback = tk.Spec.Permission
				out = appendPermissions(out, ref, nil, sub.PermissionVariants)
				out = appendPermissions(out,
					fmt.Sprintf("SpiceboxToolkit/%s default permission, inherited by %s", tk.Name, via),
					fallback, nil)
				continue
			}
			out = appendPermissions(out, ref, fallback, sub.PermissionVariants)
		}
	}

	for _, sc := range sidecarToolboxes {
		for _, tool := range sc.Spec.Tools {
			out = appendPermissions(out, fmt.Sprintf("SidecarToolbox/%s tool/%s", sc.Name, tool.Name),
				tool.Permission, tool.PermissionVariants)
		}
	}
	return out
}

// subcommandLabel names a subcommand path for an error message. The bare
// binary has an empty path, which would otherwise render as nothing at all.
func subcommandLabel(path []string) string {
	if len(path) == 0 {
		return "(bare command)"
	}
	return strings.Join(path, " ")
}

// appendPermissions appends a declarer's own permission plus every variant's,
// each under a ref that says which of the two it is — an author told only the
// tool's name would go looking at its base permission for a check that lives in
// permissionVariants.
func appendPermissions(
	out []permissionSource,
	ref string,
	base *authz.Permission,
	variants []authz.PermissionVariant,
) []permissionSource {
	if base != nil {
		out = append(out, permissionSource{ref: ref, permission: *base})
	}
	for i, v := range variants {
		out = append(out, permissionSource{ref: fmt.Sprintf("%s permissionVariants[%d]", ref, i), permission: v.Check})
	}
	return out
}
