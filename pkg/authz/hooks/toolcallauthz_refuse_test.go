package hooks_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/hooks"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// recordedDecision is one RecordDecision call.
type recordedDecision struct {
	perm authz.Permission
	res  authz.Result
}

// TestToolCallAuthz_UndispatchableCall pins what the hook does with a call its
// tool says can never be dispatched — a subcommand the toolspec excludes — when
// the check that call would face is one that asks a human on denial.
//
// Refused, it must be a plain deny in every mode the hook acts in: no check,
// no approval ask, and no permissive pass. Not refused, the hook behaves exactly
// as it did before the refusal existed.
func TestToolCallAuthz_UndispatchableCall(t *testing.T) {
	const reason = `gitlike_gh: subcommand "admin purge" of crmctl is not allowed by toolspec "crm-read"`
	// A readwrite check on a type with no standing: denied, it asks in
	// enforcing mode and proceeds in permissive.
	perm := authz.Permission{
		StateImpact: authz.Readwrite,
		Check:       &authz.PermissionCheck{ResourceType: "ledger_access", Permission: "write", ResourceIDTemplate: "all"},
	}

	cases := []struct {
		name    string
		mode    string
		refused bool

		wantVerdict  pipeline.Verdict
		wantAsk      bool
		wantChecked  bool
		wantRecorded authz.Result
	}{
		{
			name: "enforcing, refused: denied outright, no check and no approval ask",
			mode: "enforcing", refused: true,
			wantVerdict:  pipeline.Deny,
			wantRecorded: authz.Result{Outcome: authz.OutcomeDenied, Message: reason, EnforceOverride: authz.EnforceAlways},
		},
		{
			name: "permissive, refused: denied outright, the permissive bypass does not let it proceed",
			mode: "permissive", refused: true,
			wantVerdict:  pipeline.Deny,
			wantRecorded: authz.Result{Outcome: authz.OutcomeDenied, Message: reason, EnforceOverride: authz.EnforceAlways},
		},
		{
			name:        "enforcing, not refused: unchanged, the denied check asks for approval",
			mode:        "enforcing",
			wantVerdict: pipeline.Allow, wantAsk: true, wantChecked: true,
			wantRecorded: authz.Result{Outcome: authz.OutcomeDenied, Message: "checker says no"},
		},
		{
			name:        "permissive, not refused: unchanged, the denied check proceeds without asking",
			mode:        "permissive",
			wantVerdict: pipeline.Allow, wantChecked: true,
			wantRecorded: authz.Result{Outcome: authz.OutcomeDenied, Message: "checker says no"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := &fakeChecker{result: authz.Result{Outcome: authz.OutcomeDenied, Message: "checker says no"}}
			var asksBuilt int
			var recorded []recordedDecision
			var refuseSawArgs map[string]any
			h := hooks.NewToolCallAuthz(hooks.ToolCallAuthzDeps{
				Mode:              tc.mode,
				Checker:           chk,
				ResolvePermission: permResolverFor(perm),
				RefuseCall: func(_ string, args map[string]any) (string, bool) {
					refuseSawArgs = args
					if tc.refused {
						return reason, true
					}
					return "", false
				},
				BuildApprovalAsk: func(ctx context.Context, in pipeline.Input, args map[string]any, p authz.Permission, j string) (*pipeline.ApprovalAsk, error) {
					asksBuilt++
					return simpleApprovalAskBuilder(ctx, in, args, p, j)
				},
				RecordDecision: func(_ context.Context, _ string, p authz.Permission, res authz.Result, _ authz.Inputs) {
					recorded = append(recorded, recordedDecision{perm: p, res: res})
				},
			})

			dec := h.Eval(context.Background(), pipeline.Input{
				Point: pipeline.PreToolCall,
				Tool: &pipeline.ToolCallInfo{
					Name: "gitlike_gh",
					Args: json.RawMessage(`{"operation_id":"op-1","_reason":"cleanup","args":["admin","purge"]}`),
				},
			})

			assert.Equal(t, tc.wantVerdict, dec.Verdict)
			assert.Equal(t, tc.wantAsk, dec.Approval != nil, "approval ask on the decision")
			if tc.wantAsk {
				assert.Equal(t, 1, asksBuilt)
			} else {
				assert.Zero(t, asksBuilt, "no approval ask may even be built")
			}
			assert.Equal(t, tc.wantChecked, chk.gotP.Check != nil, "whether the checker ran")
			if tc.refused {
				assert.Equal(t, reason, dec.Reason, "the model is handed the tool's own reason")
			}
			assert.Equal(t, []any{"admin", "purge"}, refuseSawArgs["args"],
				"the tool must be asked with the RAW argv, which is what identifies the subcommand")

			require.Len(t, recorded, 1, "the decision must be recorded exactly once")
			assert.Equal(t, tc.wantRecorded, recorded[0].res, "the record must say why")
			assert.Equal(t, "ledger_access", recorded[0].perm.Check.ResourceType,
				"the record names the check the call would have faced")
		})
	}
}

// A refusal does not depend on the permission resolving: the call cannot run
// either way. The audit record is skipped, since there is no check to describe.
func TestToolCallAuthz_UndispatchableCall_PermissionDoesNotResolve(t *testing.T) {
	recorded := 0
	h := hooks.NewToolCallAuthz(hooks.ToolCallAuthzDeps{
		Mode:    "enforcing",
		Checker: &fakeChecker{},
		ResolvePermission: func(string, map[string]any) (authz.Permission, error) {
			return authz.Permission{}, assert.AnError
		},
		RefuseCall:     func(string, map[string]any) (string, bool) { return "cannot run", true },
		RecordDecision: func(context.Context, string, authz.Permission, authz.Result, authz.Inputs) { recorded++ },
	})

	dec := h.Eval(context.Background(), pipeline.Input{
		Point: pipeline.PreToolCall,
		Tool:  &pipeline.ToolCallInfo{Name: "gitlike_gh", Args: json.RawMessage(`{}`)},
	})

	assert.Equal(t, pipeline.Deny, dec.Verdict)
	assert.Equal(t, "cannot run", dec.Reason)
	assert.Zero(t, recorded)
}
