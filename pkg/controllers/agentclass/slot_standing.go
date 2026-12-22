package agentclass

import (
	"fmt"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	guardianschema "github.com/authzed/openagentprimitives/pkg/authz/guardian/schema"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

// resolveStandingFor decides how approval for a resource type is governed:
// whether SpiceDB says who may approve (StandingRequired, plus the permission
// they must hold), or nothing local does and the session's approvers decide
// (StandingSessionOnly).
//
// Returns an ERROR when no reachable fragment declares a standing for the type.
// There is no default and there deliberately cannot be one: guessing
// session-only silently widens who may approve a type nobody classified, and
// guessing required makes a forge-governed type permanently unbindable. Both
// are silent, so an undeclared type is refused and the AgentClass says why.
//
// STRICTEST fragment wins when several declare the same type. Composition is
// global, so two toolkits can contribute the same definition, and resolving to
// the laxer answer would let adding an unrelated toolkit quietly weaken a type
// somebody deliberately marked required. The loop never breaks early on a
// required match, so this holds regardless of declaration order.
func resolveStandingFor(
	resourceType string,
	mcpServers []spiceboxv1alpha1.MCPServer,
	toolkits []spiceboxv1alpha1.SpiceboxToolkit,
	sidecarToolboxes []spiceboxv1alpha1.SidecarToolbox,
	veto map[string]struct{},
) (standing, approverPermission string, err error) {
	var declared bool
	for _, res := range standingSources(mcpServers, toolkits, sidecarToolboxes) {
		if res.Name != resourceType {
			continue
		}
		if verr := res.ValidateStanding(); verr != nil {
			return "", "", verr
		}
		declared = true
		if res.Standing == spiceboxv1alpha1.StandingRequired {
			standing = spiceboxv1alpha1.StandingRequired
			approverPermission = res.ApproverPermission
		} else if standing == "" {
			standing = spiceboxv1alpha1.StandingSessionOnly
		}
	}
	if !declared {
		return "", "", fmt.Errorf(
			"resource type %q declares no standing; every type must state whether SpiceDB governs who may approve it (standing: %q with an approverPermission) or nothing local does (standing: %q). There is no default",
			resourceType, spiceboxv1alpha1.StandingRequired, spiceboxv1alpha1.StandingSessionOnly)
	}

	// The admin veto is a CEILING no fragment may widen past, so it is applied
	// after the fragments rather than before: it can only tighten the answer.
	//
	// It can also be unsatisfiable. Forcing `required` on a type that names no
	// approverPermission leaves the router with no pool to resolve, which would
	// dead-end every approval for it. That is refused out loud rather than
	// written to status, because a silently unapprovable type is the exact
	// failure this whole change exists to remove.
	if _, vetoed := veto[resourceType]; vetoed {
		if approverPermission == "" {
			return "", "", fmt.Errorf(
				"resource type %q is forced to standing %q by requireStandingFor, but declares no approverPermission, so no one could ever be resolved to approve it; the type's schema must name the permission an approver holds",
				resourceType, spiceboxv1alpha1.StandingRequired)
		}
		return spiceboxv1alpha1.StandingRequired, approverPermission, nil
	}
	return standing, approverPermission, nil
}

// checkSlotNotAudience refuses a slot whose effective permissions include a
// memory audience permission (view_memory, view_document;
// guardianschema.IsMemoryAudiencePermission).
//
// The schema composer refuses the same slot, and keeps doing so as the
// backstop, but it refuses by failing the GLOBAL schema composition: one class
// declaring it stops every schema write in the cluster until it is fixed.
// Refused at admission (validateSlotDeclarations, which runs before the
// class's slot pairs are written to its AgentSessionGrants), the one class is
// refused on its own, with the permission named, and composition never sees
// the slot.
func checkSlotNotAudience(permissions []string) error {
	for _, p := range permissions {
		if guardianschema.IsMemoryAudiencePermission(p) {
			return fmt.Errorf(
				"the slot names %q, which is a memory audience permission: it says who may read the resource's memory or documents, "+
					"and a slot composes over the permission it names, so granting it would change that audience. "+
					"Name the write side (write_memory or %s) instead",
				p, memory.PermissionWriteDocument)
		}
	}
	return nil
}

// checkDocumentAudience refuses a slot that grants write_document on a type no
// reachable fragment gives a view_document permission.
//
// write_document lets a session revise the resource's documents, and
// view_document is the only thing that says who may read them. Without it the
// revisions an agent writes have no audience: nobody could ever be shown them,
// and nothing would say so — the slot reads as a working capability while
// every document it produces is unreadable. Refused at admission so the author
// learns it here, with the type and both permissions named.
//
// permissions is the slot's EFFECTIVE set (AuthzSlot.EffectivePermissions), so
// write_document named in either Permission or Permissions is caught.
//
// Walks the same fragments resolveStandingFor does, and any one of them
// declaring view_document on the type is enough: composition is global, so
// the composed definition carries a permission whichever fragment contributed
// it. Like standing, only the STRUCTURED resources are read — a view_document
// written solely in a fragment's rawZed is not seen here, and the class is
// refused (the fail-closed direction).
func checkDocumentAudience(
	resourceType string,
	permissions []string,
	mcpServers []spiceboxv1alpha1.MCPServer,
	toolkits []spiceboxv1alpha1.SpiceboxToolkit,
	sidecarToolboxes []spiceboxv1alpha1.SidecarToolbox,
) error {
	if !containsString(permissions, memory.PermissionWriteDocument) {
		return nil
	}
	for _, res := range standingSources(mcpServers, toolkits, sidecarToolboxes) {
		if res.Name != resourceType {
			continue
		}
		for _, p := range res.Permissions {
			if p.Name == memory.PermissionViewDocument {
				return nil
			}
		}
	}
	return fmt.Errorf(
		"the slot grants %q but resource type %q declares no %q permission; %s is who may read the documents %s writes, "+
			"so without it nothing an agent writes there could ever be shown to anyone. Declare %s on the type, or drop %s from the slot",
		memory.PermissionWriteDocument, resourceType, memory.PermissionViewDocument,
		memory.PermissionViewDocument, memory.PermissionWriteDocument,
		memory.PermissionViewDocument, memory.PermissionWriteDocument)
}

// standingSources flattens every schema fragment reachable from this class.
// Mirrors keyingSources in slot_valuekey.go, which walks the same three CR
// kinds for the value→id transform chains — kept as a separate function
// because that one walks TOOLS (checks) and this one walks SCHEMA RESOURCES,
// a different part of the same CRs.
func standingSources(
	mcpServers []spiceboxv1alpha1.MCPServer,
	toolkits []spiceboxv1alpha1.SpiceboxToolkit,
	sidecarToolboxes []spiceboxv1alpha1.SidecarToolbox,
) []spiceboxv1alpha1.SpiceDBResource {
	var out []spiceboxv1alpha1.SpiceDBResource
	for _, srv := range mcpServers {
		if srv.Spec.SpiceDBSchema != nil {
			out = append(out, srv.Spec.SpiceDBSchema.Resources...)
		}
	}
	for _, tk := range toolkits {
		if tk.Spec.SpiceDBSchema != nil {
			out = append(out, tk.Spec.SpiceDBSchema.Resources...)
		}
	}
	// SidecarToolbox fragments are governed exactly like MCPServer ones: a
	// sidecar tool's read/egress data is tainted by the resource type its
	// toolResourceMap names, and an approval on that leak needs the type's
	// standing. Omitting sidecars here made every sidecar-declared type read as
	// "no standing", which fail-closes the leak approval before it can prompt.
	for _, sc := range sidecarToolboxes {
		if sc.Spec.SpiceDBSchema != nil {
			out = append(out, sc.Spec.SpiceDBSchema.Resources...)
		}
	}
	return out
}
