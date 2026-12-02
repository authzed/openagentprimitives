package runner

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/sandbox"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/hooks"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/spec"
	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/toolkit"
)

// denyingChecker denies every check and counts how many it was asked to make.
type denyingChecker struct{ calls int }

func (d *denyingChecker) CheckToolCall(context.Context, authz.Permission, authz.Inputs) authz.Result {
	d.calls++
	return authz.Result{Outcome: authz.OutcomeDenied, Message: "no relationship"}
}

// crmctlTool is a real sandbox tool over a toolkit with two subcommands: `list`
// and `admin purge`, the latter checking a type an approval could never be
// routed for. Its toolspec allows only `list`.
func crmctlTool() *sandbox.SandboxTool {
	check := func(resourceType string, impact authz.StateImpact) *authz.Permission {
		return &authz.Permission{
			StateImpact: impact,
			Check:       &authz.PermissionCheck{ResourceType: resourceType, Permission: "use", ResourceIDTemplate: "all"},
		}
	}
	return sandbox.NewSandboxTool(sandbox.SandboxOpts{
		BundleName: "ops", Suffix: "crmctl",
		Toolkit: &toolkit.Toolkit{
			Name: "crmctl",
			Subcommands: []toolkit.Subcommand{
				{Path: []string{"list"}, Permission: check("tracker_issue", authz.Readonly)},
				{Path: []string{"admin", "purge"}, Permission: check("ledger_access", authz.Readwrite)},
			},
		},
		Spec: &spec.Spec{Name: "crm-read", AllowSubcommands: []string{"list"}},
	})
}

// TestToolCallAuthz_SandboxSubcommandTheToolspecExcludes drives the real
// undispatchable-call and tool-call authorization hooks, wired the way the Loop
// wires them, over a real sandbox tool. It is the end-to-end form of the rule the AgentClass controller
// relies on at admission: a subcommand a class's toolspec excludes is never
// authorized, so a check it names can never raise an approval.
//
// Without the early refusal the hook resolved `admin purge` to its own
// permission regardless of the toolspec: in enforcing mode it built an approval
// ask for a call the validator would refuse at dispatch, and in permissive mode
// it let the call through to dispatch.
func TestToolCallAuthz_SandboxSubcommandTheToolspecExcludes(t *testing.T) {
	cases := []struct {
		name        string
		mode        string
		argv        string
		wantVerdict pipeline.Verdict
		wantAsk     bool
		wantChecks  int
	}{
		{
			name: "enforcing, excluded subcommand: denied outright, nothing checked and no approval asked",
			mode: ToolAuthModeEnforcing, argv: `["admin","purge"]`,
			wantVerdict: pipeline.Deny,
		},
		{
			name: "permissive, excluded subcommand: denied outright, it does not proceed to dispatch",
			mode: ToolAuthModePermissive, argv: `["admin","purge"]`,
			wantVerdict: pipeline.Deny,
		},
		{
			name: "enforcing, argv naming no subcommand: denied outright",
			mode: ToolAuthModeEnforcing, argv: `["bogus"]`,
			wantVerdict: pipeline.Deny,
		},
		{
			name: "enforcing, allowed subcommand: unchanged, the denied check asks for approval",
			mode: ToolAuthModeEnforcing, argv: `["list"]`,
			wantVerdict: pipeline.Allow, wantAsk: true, wantChecks: 1,
		},
		{
			name: "permissive, allowed subcommand: unchanged, the denied check proceeds",
			mode: ToolAuthModePermissive, argv: `["list"]`,
			wantVerdict: pipeline.Allow, wantChecks: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl := crmctlTool()
			l := &Loop{AgentName: "demo-agent", ToolAuthMode: tc.mode, Tools: []tool.Tool{tl}}
			deps := l.toolCallAuthzDeps()
			chk := &denyingChecker{}
			deps.Checker = chk
			asks := 0
			deps.BuildApprovalAsk = func(context.Context, pipeline.Input, map[string]any, authz.Permission, string) (*pipeline.ApprovalAsk, error) {
				asks++
				return &pipeline.ApprovalAsk{Kind: "tool_call"}, nil
			}

			in := pipeline.Input{
				Point: pipeline.PreToolCall,
				Tool: &pipeline.ToolCallInfo{
					Name: tl.Name(),
					Args: json.RawMessage(`{"operation_id":"op-1","_reason":"demo","args":` + tc.argv + `}`),
				},
			}
			// The two hooks in pipeline order, stopping at the first deny as the
			// executor does.
			dec := hooks.NewUndispatchableCall(deps).Eval(context.Background(), in)
			if dec.Verdict != pipeline.Deny {
				dec = hooks.NewToolCallAuthz(deps).Eval(context.Background(), in)
			}

			assert.Equal(t, tc.wantVerdict, dec.Verdict, "reason=%s", dec.Reason)
			assert.Equal(t, tc.wantAsk, dec.Approval != nil, "approval ask on the decision")
			if !tc.wantAsk {
				assert.Zero(t, asks, "no approval ask may be built")
			}
			assert.Equal(t, tc.wantChecks, chk.calls, "permission checks made")
			if tc.wantVerdict == pipeline.Deny {
				assert.Contains(t, dec.Reason, "cannot run")
				assert.NotContains(t, dec.Reason, "no relationship",
					"the refusal is the tool's own, not a permission denial")
			}
		})
	}
}
