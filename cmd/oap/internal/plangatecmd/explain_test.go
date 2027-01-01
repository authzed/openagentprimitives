package plangatecmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate/hold"
	"github.com/authzed/openagentprimitives/pkg/bronzethread"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/approval"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

// Embed a nil Memory so an unexpected write or a non-query read fails the test.
type explainQueryOnly struct {
	memory.Memory
	query func(context.Context, memory.Query) (memory.QueryResult, error)
}

func (m explainQueryOnly) Query(ctx context.Context, q memory.Query) (memory.QueryResult, error) {
	return m.query(ctx, q)
}

// Use the bronze scenario's plan declarations for the persisted CLI fixture.
// The bronze driver asserts on governed tool results and does not run Cobra.
func explainFixturePlans(t *testing.T) (plangate.Plan, plangate.Plan) {
	t.Helper()
	raw, err := os.ReadFile("../../../../test/e2e/bronzethread/testdata/plangate-explain/bundle.json")
	require.NoError(t, err)
	var bundle bronzethread.Bundle
	require.NoError(t, json.Unmarshal(raw, &bundle))
	require.NoError(t, bundle.Validate())
	var plans []plangate.Plan
	for _, step := range bundle.LLM {
		for _, part := range step.Reply {
			if part.ToolUse == nil || part.ToolUse.Name != "update_plan" {
				continue
			}
			var args struct{ Phases []plangate.AuthoredPhase }
			require.NoError(t, json.Unmarshal(part.ToolUse.Args, &args))
			var surface []permsurface.Descriptor
			require.Len(t, args.Phases, 1)
			for _, permission := range args.Phases[0].Permissions {
				handle, err := permsurface.ParseHandle(permission.Handle)
				require.NoError(t, err)
				surface = append(surface, permsurface.Descriptor{Handle: handle})
			}
			plan, problems := plangate.FreezeFrom(args.Phases, surface, []string{"crm_company"})
			require.Empty(t, problems)
			plans = append(plans, plan)
		}
	}
	require.Len(t, plans, 2)
	require.Len(t, plans[0].Phases[0].Permissions, 2)
	require.Len(t, plans[1].Phases[0].Permissions, 1)
	return plans[0], plans[1]
}

func TestExplainCLI(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	mem := memory.NewLocal(inmem.NewBackend())
	scope := memory.Scope{Kind: "session", ID: "demo/one"}
	other := memory.Scope{Kind: "session", ID: "demo/two"}
	session := &v1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "demo", UID: "cli-session"}}
	kube := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithObjects(session).Build()
	hold.Setup(hold.NewDenialStreak(hold.DenialStreakDeps{Threshold: 2, Mem: mem, Client: kube}))
	t.Cleanup(hold.Teardown)
	const secret = "PRIVATE_RECORD_VALUE"
	prior, current := explainFixturePlans(t)
	read := current.Phases[0].Permissions[0]
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	put := func(plan plangate.Plan, event string) {
		r := plangate.PhaseAuthorityRecord(plan, 0, nil)
		r.Event, r.PlanDigest, r.At = event, plan.Digest(), at
		at = at.Add(time.Second)
		if event == plangateaudit.EventPhaseApproved {
			r.Provenance = "plan_gate:approved"
		}
		if event == plangateaudit.EventGateAllowed {
			r.UseID, r.Handle, r.Mode, r.Outcome = "read-1", read.String(), "enforcing", plangateaudit.OutcomeAllow
			r.CardJSON, r.PhaseOutcome, r.Tool = secret, secret, secret
		}
		require.NoError(t, plangateaudit.Record(ctx, mem, scope, r))
	}
	put(prior, plangateaudit.EventPlanApproved)
	put(prior, plangateaudit.EventPhaseApproved)
	put(current, plangateaudit.EventPlanApproved)
	put(current, plangateaudit.EventGateAllowed)
	var outside permsurface.Handle
	for _, handle := range prior.Phases[0].Permissions {
		if handle != read {
			outside = handle
		}
	}
	for _, useID := range []string{"deny-1", "deny-2"} {
		r := plangate.PhaseAuthorityRecord(current, 0, nil)
		r.Event, r.PlanDigest, r.At = plangateaudit.EventGateWouldDeny, current.Digest(), at
		r.UseID, r.Handle, r.Mode, r.Outcome = useID, outside.String(), "enforcing", plangateaudit.OutcomeDenied
		at = at.Add(time.Second)
		require.NoError(t, plangateaudit.Record(ctx, mem, scope, r))
	}
	require.NoError(t, approval.RecordOutcome(ctx, mem, other, "read-1", approval.Outcome{Decision: "denied", Reason: secret}))
	run := func(mem memory.Memory, args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		cmd := newPlanGateExplainCmd(func(ctx context.Context, session, id string) (callExplanation, error) {
			require.Equal(t, "one", session)
			report, err := readCallExplanation(ctx, mem, scope, id)
			if err == nil {
				report.readHolds(ctx, kube, "demo", session)
			}
			return report, err
		})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		require.NotContains(t, out.String(), secret)
		if err != nil {
			require.NotContains(t, err.Error(), secret)
		}
		return out.String(), err
	}
	readonly := explainQueryOnly{query: mem.Query}
	raw, err := run(readonly, "one", "--use-id", "read-1", "--json")
	require.NoError(t, err)
	var report callExplanation
	require.NoError(t, json.Unmarshal([]byte(raw), &report))
	require.Equal(t, "no_record", report.ToolApproval.Request)
	require.Equal(t, "no_record", report.ToolApproval.Outcome)
	require.Equal(t, "no_record", report.ToolApprovalStatus)
	require.Equal(t, current.Digest(), report.PlanDigest)
	require.Equal(t, prior.Digest(), report.Grants[0].PlanDigest)
	require.Equal(t, [][]string{{"g1"}}, report.Analysis.MinimalSets)
	require.True(t, report.Analysis.Complete)
	require.Equal(t, []string{"g1"}, report.Analysis.NecessaryGrants)
	require.Equal(t, "unverified", report.ToolExecution)
	require.Len(t, report.Holds, 1)
	require.Equal(t, "observed_input", report.Holds[0].CallRelation, "an allowed reset is not the hold trigger")
	t.Logf("Sanitized JSON:\n%s", raw)

	denialOutput, err := run(readonly, "one", "--use-id", "deny-2", "--json")
	require.NoError(t, err)
	var denial callExplanation
	require.NoError(t, json.Unmarshal([]byte(denialOutput), &denial))
	require.Len(t, denial.Holds, 1)
	require.Equal(t, "triggering_append", denial.Holds[0].CallRelation)
	require.Equal(t, [][]string{{"d2", "d3"}}, denial.Holds[0].Replay.MinimalSets)
	t.Logf("Sanitized hold JSON:\n%s", denialOutput)
	require.NoError(t, approval.RecordRequest(ctx, mem, scope, "read-1", approval.Request{Approver: secret, ToolName: secret, Reason: secret}))
	out, err := run(readonly, "one", "--use-id", "read-1")
	require.NoError(t, err)
	require.Contains(t, out, "Tool-call approval status pending")
	require.NoError(t, approval.RecordOutcome(ctx, mem, scope, "read-1", approval.Outcome{Decision: "approved", Approver: secret}))
	out, err = run(readonly, "one", "--use-id", "read-1")
	require.NoError(t, err)
	require.Contains(t, out, "Linked outcome approved")
	require.Contains(t, out, "linked_outcome_order_relative_to_gate_unverified")
	require.Contains(t, out, "Linked approval attribution unverified")
	require.Contains(t, out, "Phase coverage carried")
	t.Logf("Sanitized text:\n%s", out)

	require.NoError(t, approval.RecordOutcome(ctx, mem, scope, "read-1", approval.Outcome{Decision: "denied", Approver: secret}))
	out, err = run(readonly, "one", "--use-id", "read-1")
	require.NoError(t, err)
	require.Contains(t, out, "Linked outcome unknown")
	t.Logf("Sanitized incomplete evidence:\n%s", out)

	incomplete := explainQueryOnly{query: func(ctx context.Context, q memory.Query) (memory.QueryResult, error) {
		result, err := mem.Query(ctx, q)
		result.Truncated = true
		return result, err
	}}
	out, err = run(incomplete, "one", "--use-id", "read-1", "--json")
	require.NoError(t, err)
	require.Contains(t, out, "audit_history_incomplete")
	require.Contains(t, out, `"complete": false`)
	_, err = run(readonly, "one")
	require.ErrorContains(t, err, "nonempty --use-id")
	denied := explainQueryOnly{query: func(ctx context.Context, q memory.Query) (memory.QueryResult, error) {
		if q.Kinds[0] == approval.KindName {
			return memory.QueryResult{}, errors.New(secret)
		}
		return mem.Query(ctx, q)
	}}
	out, err = run(denied, "one", "--use-id", "read-1", "--json")
	require.ErrorContains(t, err, "check session memory access")
	require.Empty(t, out)
}
