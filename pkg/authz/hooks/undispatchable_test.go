package hooks_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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

// evalRefusalThenAuthz runs the two hooks in pipeline order — UndispatchableCall
// ahead of ToolCallAuthz, both from one set of deps as the runner builds them —
// and stops at the first deny, as the executor does.
func evalRefusalThenAuthz(deps hooks.ToolCallAuthzDeps, in pipeline.Input) pipeline.Decision {
	if dec := hooks.NewUndispatchableCall(deps).Eval(context.Background(), in); dec.Verdict == pipeline.Deny {
		return dec
	}
	return hooks.NewToolCallAuthz(deps).Eval(context.Background(), in)
}

// TestUndispatchableCall_AheadOfToolCallAuthz pins what happens to a call its
// tool says can never be dispatched — a subcommand the toolspec excludes — when
// the check that call would face is one that asks a human on denial.
//
// Refused, it must be a plain deny whatever the tool-call mode: no check, no
// approval ask, and no permissive pass. Not refused, tool-call authorization
// behaves exactly as it did before the refusal existed.
func TestUndispatchableCall_AheadOfToolCallAuthz(t *testing.T) {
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
			deps := hooks.ToolCallAuthzDeps{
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
			}

			dec := evalRefusalThenAuthz(deps, pipeline.Input{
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
// The same holds under toolCalls.mode disabled, which records no authz
// decisions at all — the refusal itself still stands there, because the plan
// gate can be on while tool-call authorization is off.
func TestUndispatchableCall_RefusesEvenWhenNothingCanBeRecorded(t *testing.T) {
	resolves := permResolverFor(authz.Permission{
		StateImpact: authz.Readwrite,
		Check:       &authz.PermissionCheck{ResourceType: "ledger_access", Permission: "write"},
	})
	cases := []struct {
		name    string
		mode    string
		resolve func(string, map[string]any) (authz.Permission, error)
	}{
		{
			name: "enforcing, permission does not resolve: denied, nothing recorded",
			mode: "enforcing",
			resolve: func(string, map[string]any) (authz.Permission, error) {
				return authz.Permission{}, assert.AnError
			},
		},
		{name: "disabled: denied, nothing recorded", mode: "disabled", resolve: resolves},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorded := 0
			h := hooks.NewUndispatchableCall(hooks.ToolCallAuthzDeps{
				Mode:              tc.mode,
				ResolvePermission: tc.resolve,
				RefuseCall:        func(string, map[string]any) (string, bool) { return "cannot run", true },
				RecordDecision:    func(context.Context, string, authz.Permission, authz.Result, authz.Inputs) { recorded++ },
			})

			dec := h.Eval(context.Background(), pipeline.Input{
				Point: pipeline.PreToolCall,
				Tool:  &pipeline.ToolCallInfo{Name: "gitlike_gh", Args: json.RawMessage(`{}`)},
			})

			assert.Equal(t, pipeline.Deny, dec.Verdict)
			assert.Equal(t, "cannot run", dec.Reason)
			assert.Zero(t, recorded)
		})
	}
}

// Arguments the hook cannot read are not its to judge: it must not ask the tool
// about a call it could not decode, and must not refuse on its own account. It
// must also say so. Nothing downstream is guaranteed to — tool-call
// authorization denies unreadable arguments, but it is not registered under
// toolCalls.mode disabled, where the tool's own decoding at dispatch is the
// only thing left to stop the call — so without the log line a malformed call
// passes this hook with no trace of having been seen.
func TestUndispatchableCall_UnreadableArgsAreNotJudgedAndAreLogged(t *testing.T) {
	cases := []struct {
		name string
		mode string
		args string
	}{
		{name: "enforcing, broken JSON: not judged, logged", mode: "enforcing", args: `{not json`},
		{name: "disabled, broken JSON: not judged, logged", mode: "disabled", args: `{not json`},
		{name: "enforcing, JSON that is not an object: not judged, logged", mode: "enforcing", args: `["admin","purge"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			refuseCalls, recorded := 0, 0
			h := hooks.NewUndispatchableCall(hooks.ToolCallAuthzDeps{
				Mode:   tc.mode,
				Logger: slog.New(slog.NewJSONHandler(&logged, nil)),
				RefuseCall: func(string, map[string]any) (string, bool) {
					refuseCalls++
					return "cannot run", true
				},
				RecordDecision: func(context.Context, string, authz.Permission, authz.Result, authz.Inputs) { recorded++ },
			})

			dec := h.Eval(context.Background(), pipeline.Input{
				Point: pipeline.PreToolCall,
				Tool:  &pipeline.ToolCallInfo{Name: "gitlike_gh", Args: json.RawMessage(tc.args)},
			})

			assert.Equal(t, pipeline.Decision{}, dec, "unreadable arguments are passed on, not refused")
			assert.Zero(t, refuseCalls, "the tool must not be asked about arguments that did not decode")
			assert.Zero(t, recorded, "nothing was decided, so nothing is recorded as an authz decision")

			var line map[string]any
			require.NoError(t, json.Unmarshal(logged.Bytes(), &line), "exactly one log line: %q", logged.String())
			assert.Equal(t, "INFO", line["level"])
			assert.Equal(t, "gitlike_gh", line["tool"])
			assert.Equal(t, tc.mode, line["toolCallsMode"])
			assert.NotEmpty(t, line["err"], "the decode error must be on the line")
		})
	}
}

// The hook judges only what a tool refuses.
func TestUndispatchableCall_StandsAside(t *testing.T) {
	refuses := func(string, map[string]any) (string, bool) { return "cannot run", true }
	cases := []struct {
		name   string
		refuse func(string, map[string]any) (string, bool)
		in     pipeline.Input
	}{
		{
			name:   "no tool on the input: allowed through",
			refuse: refuses,
			in:     pipeline.Input{Point: pipeline.PreToolCall},
		},
		{
			name: "no refuser wired: allowed through",
			in:   pipeline.Input{Tool: &pipeline.ToolCallInfo{Name: "gitlike_gh", Args: json.RawMessage(`{}`)}},
		},
		{
			name:   "tool does not refuse: allowed through",
			refuse: func(string, map[string]any) (string, bool) { return "", false },
			in:     pipeline.Input{Tool: &pipeline.ToolCallInfo{Name: "gitlike_gh", Args: json.RawMessage(`{}`)}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := hooks.NewUndispatchableCall(hooks.ToolCallAuthzDeps{Mode: "enforcing", RefuseCall: tc.refuse})
			assert.Equal(t, pipeline.Decision{}, h.Eval(context.Background(), tc.in))
		})
	}
}
