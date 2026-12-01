// pkg/controllers/agentclass/tool_approval_standing_reconcile_test.go
//
// Untagged (unit tier): drives the real Reconcile against a fake client to pin
// the CALL SITE of validateToolApprovalStandings, not just the function. The
// direct-function test in tool_approval_standing_test.go proves the rule; this
// proves the reconciler invokes it with the class's own tool-call mode.
package agentclass_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// rawOnlyType is a resource type a tool checks but no fixture fragment declares
// under spicedbSchema.resources — the shape a type defined only in rawZed has.
const rawOnlyType = "ledger_access"

// rawOnlyCheckClass builds a class bound to one server whose only tool checks
// rawOnlyType, running tool-call authz in mode.
func rawOnlyCheckClass(name, mode string) (*spiceboxv1alpha1.AgentClass, *spiceboxv1alpha1.MCPServer) {
	ac := newClass(name)
	ac.Spec.Authz = &spiceboxv1alpha1.AuthzBlock{ToolCalls: &spiceboxv1alpha1.ToolCallsAuthz{Mode: mode}}
	srv := declaringServer(name+"-srv", observingTool("usage_report", rawOnlyType, "", ""))
	ac.Spec.MCPServers = []spiceboxv1alpha1.AgentClassMCPServerRef{{Name: srv.Name, Ref: srv.Name}}
	return ac, srv
}

func TestReconcile_ToolCheckOnATypeWithNoStanding(t *testing.T) {
	cases := []struct {
		name        string
		mode        string
		wantRefused bool
	}{
		{name: "enforcing: Valid=False/ToolApprovalUnroutable", mode: "enforcing", wantRefused: true},
		{name: "permissive: not refused, a denied readonly call proceeds without asking", mode: "permissive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac, srv := rawOnlyCheckClass("raw-only-"+tc.mode, tc.mode)

			got := reconcileClass(t, ac, srv)

			cond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
			require.NotNil(t, cond, "the class must carry a Valid condition")
			if !tc.wantRefused {
				assert.NotEqual(t, spiceboxv1alpha1.ReasonToolApprovalUnroutable, cond.Reason,
					"message=%s", cond.Message)
				return
			}
			assert.Equal(t, metav1.ConditionFalse, cond.Status, "message=%s", cond.Message)
			assert.Equal(t, spiceboxv1alpha1.ReasonToolApprovalUnroutable, cond.Reason)
			assert.Contains(t, cond.Message, "usage_report")
			assert.Contains(t, cond.Message, rawOnlyType)
		})
	}
}
