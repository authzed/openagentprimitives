package agentclass

import (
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

// TestValidateToolApprovalStandings pins the rule that a class is refused
// exactly when a tool's approval could never be raised: its check names a
// resource type with no resolved standing AND a denial of that check asks a
// human. Where a denial does not ask — permissive mode on a readonly or
// readwrite tool, or tool-call authz disabled — the missing standing is never
// consulted, so the class is left alone.
func TestValidateToolApprovalStandings(t *testing.T) {
	const undeclared, declared = "ledger_access", "tracker_issue"
	standings := []spiceboxv1alpha1.ResolvedResourceStanding{
		{ResourceType: declared, Standing: spiceboxv1alpha1.StandingSessionOnly},
	}
	variantOnly := spiceboxv1alpha1.MCPServerTool{
		Name:       "lookup",
		Permission: &authz.Permission{StateImpact: authz.Stateless},
		PermissionVariants: []authz.PermissionVariant{{
			When:  "args.deep == true",
			Check: *standingCheckedTool("", undeclared, authz.Readonly, "").Permission,
		}},
	}

	cases := []struct {
		name     string
		mode     string
		servers  []spiceboxv1alpha1.MCPServer
		toolkits []spiceboxv1alpha1.SpiceboxToolkit
		sidecars []spiceboxv1alpha1.SidecarToolbox
		wantRef  string // "" means the class is accepted
	}{
		{
			name:    "enforcing, readonly check on an undeclared type: refused",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", undeclared, authz.Readonly, ""))},
			wantRef: "MCPServer/crm tool/lookup",
		},
		{
			name:     "enforcing, sidecar tool check on an undeclared type: refused",
			mode:     toolAuthModeEnforcing,
			sidecars: []spiceboxv1alpha1.SidecarToolbox{sidecarWithTools("crm-mcp", standingCheckedTool("usage", undeclared, authz.Readwrite, ""))},
			wantRef:  "SidecarToolbox/crm-mcp tool/usage",
		},
		{
			name: "enforcing, toolkit subcommand check on an undeclared type: refused",
			mode: toolAuthModeEnforcing,
			toolkits: []spiceboxv1alpha1.SpiceboxToolkit{{
				ObjectMeta: metav1.ObjectMeta{Name: "crmctl"},
				Spec: spiceboxv1alpha1.SpiceboxToolkitSpec{Subcommands: []spiceboxv1alpha1.ToolkitSubcommand{{
					Path:       []string{"usage", "show"},
					Permission: standingCheckedTool("", undeclared, authz.Readonly, "").Permission,
				}}},
			}},
			wantRef: "SpiceboxToolkit/crmctl usage show",
		},
		{
			name: "enforcing, toolkit-wide default check on an undeclared type: refused",
			mode: toolAuthModeEnforcing,
			toolkits: []spiceboxv1alpha1.SpiceboxToolkit{{
				ObjectMeta: metav1.ObjectMeta{Name: "crmctl"},
				Spec: spiceboxv1alpha1.SpiceboxToolkitSpec{
					Permission: standingCheckedTool("", undeclared, authz.Readonly, "").Permission,
				},
			}},
			wantRef: "SpiceboxToolkit/crmctl default permission",
		},
		{
			name:    "enforcing, undeclared type named only by a variant: refused",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", variantOnly)},
			wantRef: "MCPServer/crm tool/lookup",
		},
		{
			name:    "enforcing, check on a declared type: accepted",
			mode:    toolAuthModeEnforcing,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", declared, authz.Readonly, ""))},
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
			wantRef: "MCPServer/crm tool/send",
		},
		{
			name:    "permissive, enforceMode always on an undeclared type: refused, the deny is not bypassed",
			mode:    toolAuthModePermissive,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("lookup", undeclared, authz.Readonly, authz.EnforceAlways))},
			wantRef: "MCPServer/crm tool/lookup",
		},
		{
			name:    "disabled, external check on an undeclared type: accepted, no check runs",
			mode:    toolAuthModeDisabled,
			servers: []spiceboxv1alpha1.MCPServer{serverWithTools("crm", standingCheckedTool("send", undeclared, authz.External, ""))},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, msg := validateToolApprovalStandings(tc.mode, standings, tc.servers, tc.toolkits, tc.sidecars)
			if tc.wantRef == "" {
				assert.Empty(t, reason, "message=%s", msg)
				return
			}
			assert.Equal(t, spiceboxv1alpha1.ReasonToolApprovalUnroutable, reason)
			assert.Contains(t, msg, tc.wantRef, "the message must name the tool an author has to fix")
			assert.Contains(t, msg, undeclared, "the message must name the resource type missing a standing")
		})
	}
}

// TestValidateToolApprovalStandings_EveryEmbeddedToolkitIsRoutable drives the
// rule over the toolkits this repo ships, in the strictest mode. A shipped
// toolkit whose check names a type it declares only in rawZed would make every
// enforcing class that uses it invalid.
func TestValidateToolApprovalStandings_EveryEmbeddedToolkitIsRoutable(t *testing.T) {
	for _, lib := range embeddedtoolkits.All() {
		t.Run(lib.Name, func(t *testing.T) {
			tk, found, err := embeddedToolkitAsCR(lib.Name)
			require.NoError(t, err)
			require.True(t, found)
			tks := []spiceboxv1alpha1.SpiceboxToolkit{tk}

			standings, err := resolveResourceStandings(nil, tks, nil, nil)
			require.NoError(t, err)

			reason, msg := validateToolApprovalStandings(toolAuthModeEnforcing, standings, nil, tks, nil)
			assert.Empty(t, reason, "message=%s", msg)
		})
	}
}
