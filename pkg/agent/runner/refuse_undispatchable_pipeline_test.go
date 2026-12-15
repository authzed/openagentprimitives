package runner

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/hooks"
	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// askCountingHost is a pipeline.Host that records every approval ask the
// executor publishes, of any category, and approves each one. Approving is the
// stricter choice for these tests: a card that should never have been raised
// then lets the call carry on, rather than being masked by a denial.
type askCountingHost struct {
	mu   sync.Mutex
	asks []pipeline.ApprovalAsk
}

func (h *askCountingHost) PublishApproval(_ context.Context, a pipeline.ApprovalAsk) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asks = append(h.asks, a)
	return "req-1", nil
}

func (h *askCountingHost) AwaitDecision(context.Context, string, time.Duration) (bool, string, bool, error) {
	return true, "user:demo-approver", false, nil
}
func (*askCountingHost) Notify(context.Context, pipeline.Notice) error          { return nil }
func (*askCountingHost) SetStatus(context.Context, pipeline.StatusUpdate) error { return nil }
func (*askCountingHost) Halt(context.Context, string) error                     { return nil }
func (*askCountingHost) Audit(context.Context, []pipeline.AuditRecord) error    { return nil }

func (h *askCountingHost) askKinds() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.asks))
	for _, a := range h.asks {
		out = append(out, a.Kind)
	}
	return out
}

// crmctlPlanGatedLoop is a session over crmctlTool — `list` allowed, `admin
// purge` excluded by the toolspec — with the plan gate in planGateMode and
// tool-call authz in toolAuthMode. The plan-gate surface carries both
// subcommands' handles on purpose: the excluded one's handle being declarable
// is the worst case, since a plan can then put it inside a phase ceiling.
func crmctlPlanGatedLoop(t *testing.T, planGateMode, toolAuthMode string) (*Loop, *memory.Local) {
	t.Helper()
	mem := memory.NewLocal(inmem.NewBackend())
	handle := func(resourceType string) permsurface.Handle {
		h, err := permsurface.NewPermHandle("use", resourceType)
		require.NoError(t, err)
		return h
	}
	return &Loop{
		AgentName:    "demo-agent",
		Mem:          mem,
		SessionKey:   memory.NamespacedName{Namespace: "ns", Name: "s"},
		ToolAuthMode: toolAuthMode,
		PlanGateMode: planGateMode,
		Tools:        []tool.Tool{crmctlTool()},
		PlanGateSurface: []permsurface.Descriptor{
			{Handle: handle("tracker_issue"), StateImpact: authz.Readonly},
			{Handle: handle("ledger_access"), StateImpact: authz.Readwrite},
		},
		PlanGateMaxAutoApprove: 8,
	}, mem
}

// authzDecisionCount counts the authz decisions recorded for the test session.
func authzDecisionCount(t *testing.T, ctx context.Context, mem *memory.Local) int {
	t.Helper()
	res, err := mem.Query(ctx, memory.Query{
		Scope: memory.Scope{Kind: "session", ID: "ns/s"}, Kinds: []string{"authz_decision"},
	})
	require.NoError(t, err)
	return len(res.Entries)
}

// TestPreToolCallPipeline_UndispatchableCallReachesNoGate runs the Loop's real
// PreToolCall pipeline — every hook the Loop registers, in its registered
// order, through the real executor — over a sandbox call the toolspec makes
// undispatchable, with the plan gate ON.
//
// The plan gate runs before tool-call authorization and resolves a handle for
// every call from the tool's per-call permission, which does not consult the
// toolspec. The executor publishes a hook's approval ask before the next hook
// runs. So refusing the call in tool-call authorization was one hook too late:
// the plan gate had already recorded the call against the plan, and where the
// excluded subcommand's handle was inside the phase ceiling or the agent
// justified it, raised a phase or amendment card for a call that can never run.
//
// Refused first, the call reaches no gate: no ask of any category, nothing in
// the plan-gate log, and the one authz decision that says why.
func TestPreToolCallPipeline_UndispatchableCallReachesNoGate(t *testing.T) {
	both := []plangate.AuthoredPhase{{
		ID: "work", Label: "Read and purge", Why: "the task needs both",
		Permissions: []plangate.AuthoredPermission{
			{Handle: "perm:use:tracker_issue", Why: "to list"},
			{Handle: "perm:use:ledger_access", Why: "to purge"},
		},
	}}
	readOnly := []plangate.AuthoredPhase{{
		ID: "recon", Label: "Read", Why: "read first",
		Permissions: []plangate.AuthoredPermission{{Handle: "perm:use:tracker_issue", Why: "to list"}},
	}}

	cases := []struct {
		name          string
		planGateMode  string
		toolAuthMode  string
		phases        []plangate.AuthoredPhase
		argv          string
		justification string

		wantVerdict        pipeline.Verdict
		wantPlanGateRecs   int // records the CALL adds to the plan-gate log
		wantAuthzDecisions int
	}{
		{
			name:         "plan gate enforcing, excluded subcommand whose handle is inside the phase ceiling: refused, no phase card",
			planGateMode: "enforcing", toolAuthMode: ToolAuthModeEnforcing, phases: both,
			argv:        `["admin","purge"]`,
			wantVerdict: pipeline.Deny, wantAuthzDecisions: 1,
		},
		{
			name:         "plan gate enforcing, justified excluded subcommand outside the ceiling: refused, no amendment card",
			planGateMode: "enforcing", toolAuthMode: ToolAuthModeEnforcing, phases: readOnly,
			argv: `["admin","purge"]`, justification: "the ledger needs clearing",
			wantVerdict: pipeline.Deny, wantAuthzDecisions: 1,
		},
		{
			name:         "plan gate enforcing with no plan declared, excluded subcommand: refused by the tool, not for the missing plan",
			planGateMode: "enforcing", toolAuthMode: ToolAuthModeEnforcing,
			argv:        `["admin","purge"]`,
			wantVerdict: pipeline.Deny, wantAuthzDecisions: 1,
		},
		{
			name:         "plan gate logging, excluded subcommand: refused, and absent from the logging dataset",
			planGateMode: "logging", toolAuthMode: ToolAuthModeEnforcing, phases: both,
			argv:        `["admin","purge"]`,
			wantVerdict: pipeline.Deny, wantAuthzDecisions: 1,
		},
		{
			name:         "plan gate logging with tool-call authz permissive, excluded subcommand: refused, it does not proceed",
			planGateMode: "logging", toolAuthMode: ToolAuthModePermissive, phases: both,
			argv:        `["admin","purge"]`,
			wantVerdict: pipeline.Deny, wantAuthzDecisions: 1,
		},
		{
			name:         "plan gate logging with tool-call authz disabled, excluded subcommand: refused; no authz decision, that mode records none",
			planGateMode: "logging", toolAuthMode: ToolAuthModeDisabled, phases: both,
			argv:        `["admin","purge"]`,
			wantVerdict: pipeline.Deny,
		},
		{
			name:         "plan gate enforcing, argv naming no subcommand: refused; no authz decision, there is no check to describe",
			planGateMode: "enforcing", toolAuthMode: ToolAuthModeEnforcing, phases: both,
			argv:        `["bogus"]`,
			wantVerdict: pipeline.Deny,
		},
		{
			name:         "plan gate enforcing, allowed subcommand: unchanged, the gate records it and it runs",
			planGateMode: "enforcing", toolAuthMode: ToolAuthModePermissive, phases: readOnly,
			argv:        `["list"]`,
			wantVerdict: pipeline.Allow, wantPlanGateRecs: 1, wantAuthzDecisions: 1,
		},
		{
			name:         "plan gate logging, allowed subcommand: unchanged, the gate records it and it runs",
			planGateMode: "logging", toolAuthMode: ToolAuthModePermissive, phases: readOnly,
			argv:        `["list"]`,
			wantVerdict: pipeline.Allow, wantPlanGateRecs: 1, wantAuthzDecisions: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			l, mem := crmctlPlanGatedLoop(t, tc.planGateMode, tc.toolAuthMode)
			if tc.phases != nil {
				_, err := l.FreezeAndRecordPhases(ctx, tc.phases)
				require.NoError(t, err, "declare the plan")
			}
			before := len(planGateRecords(t, mem))
			host := &askCountingHost{}

			out, err := l.executor().Run(ctx, pipeline.PreToolCall, pipeline.Input{
				Point:   pipeline.PreToolCall,
				Session: pipeline.SessionRef{Namespace: "ns", Name: "s"},
				Tool: &pipeline.ToolCallInfo{
					Name:          l.Tools[0].Name(),
					Args:          json.RawMessage(`{"operation_id":"op-1","_reason":"demo","args":` + tc.argv + `}`),
					Justification: tc.justification,
				},
			}, host)
			require.NoError(t, err)

			assert.Equal(t, tc.wantVerdict, out.Verdict, "fired=%s reason=%s", out.FiredHook, out.Reason)
			assert.Empty(t, host.askKinds(), "no approval ask of any category may be published")
			added := planGateRecords(t, mem)[before:]
			assert.Len(t, added, tc.wantPlanGateRecs, "plan-gate records the call added: %v", eventsOf(added))
			assert.Equal(t, tc.wantAuthzDecisions, authzDecisionCount(t, ctx, mem), "authz decisions recorded")
			if tc.wantVerdict == pipeline.Deny {
				assert.Contains(t, out.Reason, "cannot run", "the refusal must be the tool's own")
			}
		})
	}
}

// TestUndispatchableCallRegistration_runsAheadOfEveryGate pins the position the
// refusal depends on. It must precede every gate that records a call or can ask
// a human about one — the plan gate, trifecta, tool-call authorization — and it
// must stay behind content inspection, with which it shares an order value: the
// registry keeps ties in registration order, so that half is a fact about the
// order the factories are registered in.
func TestUndispatchableCallRegistration_runsAheadOfEveryGate(t *testing.T) {
	assert.GreaterOrEqual(t, hooks.OrderUndispatchableCall, hooks.OrderContentGuard)
	assert.Less(t, hooks.OrderUndispatchableCall, hooks.OrderPlanGate)
	assert.Less(t, hooks.OrderUndispatchableCall, hooks.OrderTrifecta)
	assert.Less(t, hooks.OrderUndispatchableCall, hooks.OrderToolCallAuthz)

	var factories []string
	for _, f := range RegisteredHookFactories() {
		factories = append(factories, f.Name)
	}
	contentIdx, refuseIdx := indexOf(factories, "content_guard"), indexOf(factories, "undispatchable_call")
	require.GreaterOrEqual(t, contentIdx, 0, "content_guard must be a registered factory")
	require.GreaterOrEqual(t, refuseIdx, 0, "undispatchable_call must be a registered factory")
	assert.Less(t, contentIdx, refuseIdx,
		"the two share an order value, so content_guard must be REGISTERED first to run first")

	cases := []struct {
		name         string
		planGateMode string
		toolAuthMode string
		behind       []string
	}{
		{"plan gate enforcing, tool-call authz enforcing", "enforcing", ToolAuthModeEnforcing, []string{"plan_gate", "tool_call_authz"}},
		{"plan gate logging, tool-call authz permissive", "logging", ToolAuthModePermissive, []string{"plan_gate", "tool_call_authz"}},
		{"plan gate logging, tool-call authz disabled", "logging", ToolAuthModeDisabled, []string{"plan_gate"}},
		{"plan gate off, tool-call authz disabled", "", ToolAuthModeDisabled, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &Loop{PlanGateMode: tc.planGateMode, ToolAuthMode: tc.toolAuthMode}
			names := hookNamesAt(l.buildPipelineRegistry(), pipeline.PreToolCall)

			idx := indexOf(names, "undispatchable_call")
			require.GreaterOrEqual(t, idx, 0, "registered in every mode: %v", names)
			for _, gate := range tc.behind {
				gateIdx := indexOf(names, gate)
				require.GreaterOrEqual(t, gateIdx, 0, "%s must be registered: %v", gate, names)
				assert.Less(t, idx, gateIdx, "undispatchable_call must run before %s", gate)
			}
		})
	}
}
