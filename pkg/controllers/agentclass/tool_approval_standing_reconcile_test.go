// pkg/controllers/agentclass/tool_approval_standing_reconcile_test.go
//
// Untagged (unit tier): drives the real Reconcile against a fake client to pin
// the CALL SITE of validateToolApprovalStandings, not just the function. The
// direct-function test in tool_approval_standing_test.go proves the rule; this
// proves the reconciler invokes it with the class's own tool-call mode.
package agentclass_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// rawOnlyType is a resource type a tool checks but no fixture fragment declares
// under spicedbSchema.resources — the shape a type defined only in rawZed has.
const rawOnlyType = "ledger_access"

// rawOnlyCheckClass builds a class bound to one server whose only tool checks
// rawOnlyType, running tool-call authz in mode.
func rawOnlyCheckClass(name, mode string) (*spiceboxv1alpha1.AgentClass, []client.Object) {
	ac := newClass(name)
	ac.Spec.Authz = &spiceboxv1alpha1.AuthzBlock{ToolCalls: &spiceboxv1alpha1.ToolCallsAuthz{Mode: mode}}
	srv := declaringServer(name+"-srv", observingTool("usage_report", rawOnlyType, "", ""))
	ac.Spec.MCPServers = []spiceboxv1alpha1.AgentClassMCPServerRef{{Name: srv.Name, Ref: srv.Name}}
	return ac, []client.Object{srv}
}

// rawOnlySubcommandClass builds an enforcing class bound, through one toolspec,
// to a toolkit with two subcommands: `review show`, which checks a declared
// type, and `issue show`, which checks rawOnlyType. The toolspec allows
// `review show` always and `issue show` only when allowIssueShow is set — so
// the flag is exactly "can this class make the call whose approval has no
// route".
func rawOnlySubcommandClass(prefix string, allowIssueShow bool) (*spiceboxv1alpha1.AgentClass, []client.Object) {
	objs := sandboxFixture(prefix, prefix+"_cli", unrelatedTyp, "review_is_clean", true,
		func(tk *spiceboxv1alpha1.SpiceboxToolkit) {
			for i := range tk.Spec.Subcommands {
				if strings.Join(tk.Spec.Subcommands[i].Path, " ") == "issue show" {
					tk.Spec.Subcommands[i].Permission = checkOn(rawOnlyType)
				}
			}
		})
	if allowIssueShow {
		for _, o := range objs {
			if ts, ok := o.(*spiceboxv1alpha1.SpiceboxToolspec); ok {
				ts.Spec.AllowSubcommands = append(ts.Spec.AllowSubcommands, "issue show")
			}
		}
	}
	return bundleClass(prefix, "review_is_clean", prefix), objs
}

func TestReconcile_ToolCheckOnATypeWithNoStanding(t *testing.T) {
	cases := []struct {
		name  string
		build func() (*spiceboxv1alpha1.AgentClass, []client.Object)
		// wantRefusalNaming is what the ToolApprovalUnroutable message must
		// name. Empty means the class must be Valid=True.
		wantRefusalNaming []string
	}{
		{
			name: "enforcing, MCP tool check: Valid=False/ToolApprovalUnroutable naming the tool and the type",
			build: func() (*spiceboxv1alpha1.AgentClass, []client.Object) {
				return rawOnlyCheckClass("raw-only-enforcing", "enforcing")
			},
			wantRefusalNaming: []string{"usage_report", rawOnlyType},
		},
		{
			name: "permissive, MCP tool check: Valid=True, a denied readonly call proceeds without asking",
			build: func() (*spiceboxv1alpha1.AgentClass, []client.Object) {
				return rawOnlyCheckClass("raw-only-permissive", "permissive")
			},
		},
		{
			name: "enforcing, check on a subcommand the toolspec excludes: Valid=True, the class can never make that call",
			build: func() (*spiceboxv1alpha1.AgentClass, []client.Object) {
				return rawOnlySubcommandClass("raw-sub-excluded", false)
			},
		},
		{
			name: "enforcing, the same subcommand allowed by the toolspec: Valid=False/ToolApprovalUnroutable naming the subcommand, the toolspec and the type",
			build: func() (*spiceboxv1alpha1.AgentClass, []client.Object) {
				return rawOnlySubcommandClass("raw-sub-allowed", true)
			},
			wantRefusalNaming: []string{"issue show", "SpiceboxToolspec/raw-sub-allowed-spec", rawOnlyType},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac, objs := tc.build()

			got := reconcileClass(t, ac, objs...)

			cond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
			require.NotNil(t, cond, "the class must carry a Valid condition")
			if len(tc.wantRefusalNaming) == 0 {
				assert.Equal(t, metav1.ConditionTrue, cond.Status, "reason=%s message=%s", cond.Reason, cond.Message)
				return
			}
			assert.Equal(t, metav1.ConditionFalse, cond.Status, "message=%s", cond.Message)
			assert.Equal(t, spiceboxv1alpha1.ReasonToolApprovalUnroutable, cond.Reason, "message=%s", cond.Message)
			for _, want := range tc.wantRefusalNaming {
				assert.Contains(t, cond.Message, want)
			}
		})
	}
}
