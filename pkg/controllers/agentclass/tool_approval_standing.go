package agentclass

import (
	"fmt"
	"strings"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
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
// The rule is conditional on the denial actually asking, mirroring
// pkg/authz/hooks/toolcallauthz.go exactly — a class is refused only for a
// failure that is certain, never for a standing that is merely absent:
//
//   - disabled    no check runs, so nothing is ever denied.
//   - permissive  a denied readonly/readwrite call proceeds without asking; an
//     external tool still asks on every call, and a check marked enforceMode
//     always is not bypassed.
//   - enforcing   every denial asks.
//
// It proves only the STRUCTURAL dead end. It does not claim any requester will
// be denied — that is a fact about the datastore — only that one who is has no
// path forward. For an external tool, which asks whatever the check says, that
// is every call.
func validateToolApprovalStandings(
	mode string,
	standings []spiceboxv1alpha1.ResolvedResourceStanding,
	mcpServers []spiceboxv1alpha1.MCPServer,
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
	for _, src := range permissionSources(mcpServers, toolkits, sidecarToolboxes) {
		for _, perm := range src.permissions {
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
	}
	return "", ""
}

// denialAsks reports whether a denied check for perm raises an approval under
// mode, rather than proceeding. The permissive bypass is the one in
// pkg/authz/hooks/toolcallauthz.go; the two must agree.
func denialAsks(mode string, perm authz.Permission) bool {
	if mode != toolAuthModePermissive {
		return true
	}
	return perm.StateImpact == authz.External || perm.Check.EnforceMode == authz.EnforceAlways
}

// permissionSource is one declarer of tool permissions, named for an error
// message.
type permissionSource struct {
	ref         string
	permissions []authz.Permission
}

// permissionSources flattens every permission a class's tools can resolve to.
//
// Walks the same three CR kinds as keyingSources, and differs in two ways that
// keep it a separate function: it carries the whole Permission, because whether
// a denial asks depends on stateImpact, not on the check alone; and it includes
// a toolkit's toolkit-WIDE default, which gates any argv matching no
// subcommand and is therefore part of what can be denied.
func permissionSources(
	mcpServers []spiceboxv1alpha1.MCPServer,
	toolkits []spiceboxv1alpha1.SpiceboxToolkit,
	sidecarToolboxes []spiceboxv1alpha1.SidecarToolbox,
) []permissionSource {
	var out []permissionSource
	for _, srv := range mcpServers {
		for _, tool := range srv.Spec.Tools {
			out = append(out, permissionSource{
				ref:         fmt.Sprintf("MCPServer/%s tool/%s", srv.Name, tool.Name),
				permissions: permissionsFrom(tool.Permission, tool.PermissionVariants),
			})
		}
	}
	for _, tk := range toolkits {
		out = append(out, permissionSource{
			ref:         fmt.Sprintf("SpiceboxToolkit/%s default permission", tk.Name),
			permissions: permissionsFrom(tk.Spec.Permission, nil),
		})
		for _, sub := range tk.Spec.Subcommands {
			out = append(out, permissionSource{
				ref:         fmt.Sprintf("SpiceboxToolkit/%s %s", tk.Name, strings.Join(sub.Path, " ")),
				permissions: permissionsFrom(sub.Permission, sub.PermissionVariants),
			})
		}
	}
	for _, sc := range sidecarToolboxes {
		for _, tool := range sc.Spec.Tools {
			out = append(out, permissionSource{
				ref:         fmt.Sprintf("SidecarToolbox/%s tool/%s", sc.Name, tool.Name),
				permissions: permissionsFrom(tool.Permission, tool.PermissionVariants),
			})
		}
	}
	return out
}

// permissionsFrom returns a declarer's own permission plus every variant's.
func permissionsFrom(base *authz.Permission, variants []authz.PermissionVariant) []authz.Permission {
	var out []authz.Permission
	if base != nil {
		out = append(out, *base)
	}
	for _, v := range variants {
		out = append(out, v.Check)
	}
	return out
}
