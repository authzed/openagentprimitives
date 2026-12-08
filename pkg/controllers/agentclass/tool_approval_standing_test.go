package agentclass

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	embeddedtoolkits "github.com/authzed/openagentprimitives/toolkits"
)

// standingCheckedTool builds a tool whose permission checks resourceType.
func standingCheckedTool(name, resourceType string, impact authz.StateImpact, enforce authz.EnforceMode) spiceboxv1alpha1.MCPServerTool {
	return spiceboxv1alpha1.MCPServerTool{
		Name: name,
		Permission: &authz.Permission{
			StateImpact: impact,
			Check: &authz.PermissionCheck{
				ResourceType: resourceType, Permission: "view", ResourceIDTemplate: "all", EnforceMode: enforce,
			},
		},
	}
}

func serverWithTools(name string, tools ...spiceboxv1alpha1.MCPServerTool) spiceboxv1alpha1.MCPServer {
	return spiceboxv1alpha1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       spiceboxv1alpha1.MCPServerSpec{Tools: tools},
	}
}

func sidecarWithTools(name string, tools ...spiceboxv1alpha1.MCPServerTool) spiceboxv1alpha1.SidecarToolbox {
	return spiceboxv1alpha1.SidecarToolbox{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       spiceboxv1alpha1.SidecarToolboxSpec{Tools: tools},
	}
}

// toolspecAllowing builds a toolspec that binds toolkit and allows exactly the
// given space-joined subcommand paths.
func toolspecAllowing(name, toolkit string, allow ...string) spiceboxv1alpha1.SpiceboxToolspec {
	return spiceboxv1alpha1.SpiceboxToolspec{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: spiceboxv1alpha1.SpiceboxToolspecSpec{
			Toolkit:          spiceboxv1alpha1.ToolspecToolkitRef{Name: toolkit},
			AllowSubcommands: allow,
		},
	}
}

// TestValidateToolApprovalStandings pins the rule that a class is refused
// exactly when a tool's approval could never be raised: its check names a
// resource type with no resolved standing, a denial of that check asks a
// human, AND the class can make the call. Where a denial does not ask —
// permissive mode on a readonly or readwrite tool, or tool-call authz disabled
// — the missing standing is never consulted. Where the call cannot be made — a
// toolkit subcommand every binding toolspec excludes — there is nothing to
// deny. In both the class is left alone.
func TestValidateToolApprovalStandings(t *testing.T) {
	const undeclared, declared = "ledger_access", "tracker_issue"
	standings := []spiceboxv1alpha1.ResolvedResourceStanding{
		{ResourceType: declared, Standing: spiceboxv1alpha1.StandingSessionOnly},
	}
	onUndeclared := func(impact authz.StateImpact) *authz.Permission {
		return standingCheckedTool("", undeclared, impact, "").Permission
	}
	onDeclared := standingCheckedTool("", declared, authz.Readonly, "").Permission
	variantOnly := spiceboxv1alpha1.MCPServerTool{
		Name:       "lookup",
		Permission: &authz.Permission{StateImpact: authz.Stateless},
		PermissionVariants: []authz.PermissionVariant{{
			When:  "args.deep == true",
			Check: *onUndeclared(authz.Readonly),
		}},
	}
	// crmctl has one subcommand on a declared type and one, `admin purge`, on
	// the undeclared one. Which of them a class can call is the toolspec's
	// decision, and is what the toolkit rows below vary.
	crmctl := func(tweaks ...func(*spiceboxv1alpha1.SpiceboxToolkitSpec)) []spiceboxv1alpha1.SpiceboxToolkit {
		tk := spiceboxv1alpha1.SpiceboxToolkit{
			ObjectMeta: metav1.ObjectMeta{Name: "crmctl"},
			Spec: spiceboxv1alpha1.SpiceboxToolkitSpec{Subcommands: []spiceboxv1alpha1.ToolkitSubcommand{
				{Path: []string{"list"}, Permission: onDeclared},
				{Path: []string{"admin", "purge"}, Permission: onUndeclared(authz.Readwrite)},
			}},
		}
		for _, tweak := range tweaks {
			tweak(&tk.Spec)
		}
		return []spiceboxv1alpha1.SpiceboxToolkit{tk}
	}
	// defaultOnUndeclared puts the undeclared check on the toolkit-wide default
	// and adds `status`, a subcommand with no permission of its own, which is
	// the only way a dispatched call resolves to that default.
	defaultOnUndeclared := func(spec *spiceboxv1alpha1.SpiceboxToolkitSpec) {
		spec.Permission = onUndeclared(authz.Readonly)
		spec.Subcommands[1].Permission = onDeclared
		spec.Subcommands = append(spec.Subcommands, spiceboxv1alpha1.ToolkitSubcommand{Path: []string{"status"}})
	}
	// variantOnAdminPurge moves the undeclared check off `admin purge` itself
	// and onto one of its argument variants.
	variantOnAdminPurge := func(spec *spiceboxv1alpha1.SpiceboxToolkitSpec) {
		spec.Subcommands[1].Permission = onDeclared
		spec.Subcommands[1].PermissionVariants = []authz.PermissionVariant{
			{When: "args.dry == true", Check: *onDeclared},
			{When: "args.all == true", Check: *onUndeclared(authz.Readwrite)},
		}
	}
	// bareOnUndeclared gives the toolkit a bare command (path: []) checking the
	// undeclared type; a toolspec allows it with the empty string.
	bareOnUndeclared := func(spec *spiceboxv1alpha1.SpiceboxToolkitSpec) {
		spec.Subcommands = []spiceboxv1alpha1.ToolkitSubcommand{{Permission: onUndeclared(authz.Readonly)}}
	}

	cases := []struct {
		name      string
		mode      string
		servers   []spiceboxv1alpha1.MCPServer
		toolspecs []spiceboxv1alpha1.SpiceboxToolspec
		toolkits  []spiceboxv1alpha1.SpiceboxToolkit
		sidecars  []spiceboxv1alpha1.SidecarToolbox
		wantRef   string // "" means the class is accepted
	}{
		{
			name:    "enforcing, readonly check on an undeclared type: refused",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", undeclared, authz.Readonly, ""))},
			wantRef: "MCPServer/crm tool/lookup checks",
		},
		{
			name:     "enforcing, sidecar tool check on an undeclared type: refused",
			mode:     toolAuthModeEnforcing,
			sidecars: []spiceboxv1alpha1.SidecarToolbox{sidecarWithTools("crm-mcp", standingCheckedTool("usage", undeclared, authz.Readwrite, ""))},
			wantRef:  "SidecarToolbox/crm-mcp tool/usage checks",
		},
		{
			name:    "enforcing, undeclared type named only by a variant: refused, naming the variant",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", variantOnly)},
			wantRef: "MCPServer/crm tool/lookup permissionVariants[0] checks",
		},
		{
			name:    "enforcing, check on a declared type: accepted",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", declared, authz.Readonly, ""))},
		},
		{
			name:    "enforcing, passthrough tool carrying a check on an undeclared type: accepted, its denial never asks",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", undeclared, authz.Passthrough, ""))},
		},
		{
			name:    "permissive, readonly check on an undeclared type: accepted, a denial proceeds without asking",
			mode:    toolAuthModePermissive,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", undeclared, authz.Readonly, ""))},
		},
		{
			name:    "permissive, external check on an undeclared type: refused, external always asks",
			mode:    toolAuthModePermissive,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("send", undeclared, authz.External, ""))},
			wantRef: "MCPServer/crm tool/send checks",
		},
		{
			name:    "permissive, enforceMode always on an undeclared type: refused, the deny is not bypassed",
			mode:    toolAuthModePermissive,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", undeclared, authz.Readonly, authz.EnforceAlways))},
			wantRef: "MCPServer/crm tool/lookup checks",
		},
		{
			name:    "disabled, external check on an undeclared type: accepted, no check runs",
			mode:    toolAuthModeDisabled,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("send", undeclared, authz.External, ""))},
		},

		// Toolkit subcommands: reachable only through a toolspec that allows them.
		{
			name:      "enforcing, undeclared-type subcommand allowed by the toolspec: refused",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-admin", "crmctl", "list", "admin purge")},
			toolkits:  crmctl(),
			wantRef:   "SpiceboxToolkit/crmctl admin purge (allowed by SpiceboxToolspec/crm-admin) checks",
		},
		{
			name:      "enforcing, undeclared-type subcommand excluded by the toolspec: accepted, the class can never call it",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-read", "crmctl", "list")},
			toolkits:  crmctl(),
		},
		{
			name: "enforcing, subcommand excluded by one toolspec and allowed by another on the same toolkit: refused, naming the one that allows it",
			mode: toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{
				toolspecAllowing("crm-read", "crmctl", "list"),
				toolspecAllowing("crm-admin", "crmctl", "admin purge"),
			},
			toolkits: crmctl(),
			wantRef:  "SpiceboxToolkit/crmctl admin purge (allowed by SpiceboxToolspec/crm-admin) checks",
		},
		{
			name:      "enforcing, toolspec with an empty allow list: accepted, it allows nothing",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-none", "crmctl")},
			toolkits:  crmctl(),
		},
		{
			name:     "enforcing, toolkit no toolspec of the class binds: accepted, none of it is reachable",
			mode:     toolAuthModeEnforcing,
			toolkits: crmctl(),
		},
		{
			name:      "enforcing, toolspec whose toolkit did not resolve: accepted, there is nothing to walk",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-admin", "no_such_toolkit", "admin purge")},
			toolkits:  crmctl(),
		},
		{
			name:      "enforcing, undeclared-type variant on an allowed subcommand: refused, naming the variant",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-admin", "crmctl", "admin purge")},
			toolkits:  crmctl(variantOnAdminPurge),
			wantRef:   "SpiceboxToolkit/crmctl admin purge (allowed by SpiceboxToolspec/crm-admin) permissionVariants[1] checks",
		},
		{
			name:      "enforcing, undeclared-type variant on an excluded subcommand: accepted",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-read", "crmctl", "list")},
			toolkits:  crmctl(variantOnAdminPurge),
		},
		{
			name:      "enforcing, undeclared-type toolkit default inherited by an allowed subcommand: refused",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-status", "crmctl", "status")},
			toolkits:  crmctl(defaultOnUndeclared),
			wantRef:   "SpiceboxToolkit/crmctl default permission, inherited by status (allowed by SpiceboxToolspec/crm-status) checks",
		},
		{
			name:      "enforcing, undeclared-type toolkit default no allowed subcommand inherits: accepted, no dispatched call resolves to it",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-read", "crmctl", "list", "admin purge")},
			toolkits:  crmctl(defaultOnUndeclared),
		},
		{
			name:      "enforcing, undeclared-type bare command allowed as the empty string: refused",
			mode:      toolAuthModeEnforcing,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-bare", "crmctl", "")},
			toolkits:  crmctl(bareOnUndeclared),
			wantRef:   "SpiceboxToolkit/crmctl (bare command) (allowed by SpiceboxToolspec/crm-bare) checks",
		},
		{
			name:      "permissive, undeclared-type readwrite subcommand allowed by the toolspec: accepted, a denial proceeds without asking",
			mode:      toolAuthModePermissive,
			toolspecs: []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("crm-admin", "crmctl", "admin purge")},
			toolkits:  crmctl(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, msg := validateToolApprovalStandings(tc.mode, standings, tc.servers, tc.toolspecs, tc.toolkits, tc.sidecars)
			if tc.wantRef == "" {
				assert.Empty(t, reason, "message=%s", msg)
				return
			}
			assert.Equal(t, spiceboxv1alpha1.ReasonToolApprovalUnroutable, reason)
			assert.True(t, strings.HasPrefix(msg, tc.wantRef),
				"the message must open by naming exactly what an author has to fix; want prefix %q, message=%s", tc.wantRef, msg)
			assert.Contains(t, msg, undeclared, "the message must name the resource type missing a standing")
		})
	}
}

// TestValidateToolApprovalStandings_EveryEmbeddedToolkitIsRoutable drives the
// rule over the toolkits this repo ships, in the strictest mode and through a
// toolspec that allows every subcommand — the widest a class can bind one. A
// shipped toolkit whose check names a type it declares only in rawZed would
// make every enforcing class that reaches that check invalid.
func TestValidateToolApprovalStandings_EveryEmbeddedToolkitIsRoutable(t *testing.T) {
	for _, lib := range embeddedtoolkits.All() {
		t.Run(lib.Name, func(t *testing.T) {
			tk, found, err := embeddedToolkitAsCR(lib.Name)
			require.NoError(t, err)
			require.True(t, found)
			tks := []spiceboxv1alpha1.SpiceboxToolkit{tk}

			standings, err := resolveResourceStandings(nil, tks, nil, nil)
			require.NoError(t, err)

			var every []string
			for _, sub := range tk.Spec.Subcommands {
				every = append(every, strings.Join(sub.Path, " "))
			}
			require.NotEmpty(t, every, "a toolkit with no subcommands would make this test vacuous")
			specs := []spiceboxv1alpha1.SpiceboxToolspec{toolspecAllowing("every-subcommand", tk.Name, every...)}

			reason, msg := validateToolApprovalStandings(toolAuthModeEnforcing, standings, nil, specs, tks, nil)
			assert.Empty(t, reason, "message=%s", msg)
		})
	}
}
