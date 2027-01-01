package plangatecmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/memclient"
	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate/hold"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/approval"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

type callExplanation struct {
	plangate.Explanation
	ToolApproval            approval.CallEvidence `json:"toolApproval"`
	ToolApprovalStatus      string                `json:"toolApprovalStatus"`
	ToolApprovalAttribution string                `json:"toolApprovalAttribution"`
	HoldReadStatus          string                `json:"holdReadStatus"`
	Holds                   []hold.Observation    `json:"holds"`
	ToolExecution           string                `json:"toolExecution"`
	auditEntry              string
}

type explainReader func(ctx context.Context, session, useID string) (callExplanation, error)

func newPlanGateExplainCmd(read explainReader) *cobra.Command {
	var useID string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "explain <session>",
		Short: "Explain a recorded Plan Gate evaluation for one tool call",
		Long: `Explain reads the session's Plan Gate and tool-approval records for an exact
tool-use ID. The report separates the recorded verdict, phase coverage before
that event, and any linked tool-call approval outcome. Sufficiency is measured
over grant records with other recorded history held fixed. Linked outcomes have
unverified timing and necessity for the gate decision. Visible SessionHolds are reported
separately. For denial-streak holds with recorded inputs, the command replays
the observed predicate with the invocation and other history held fixed.
Neither a gate decision nor hold release establishes tool execution.
Document contents, tool responses, and agent-memory replay are outside scope.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(useID) == "" || strings.TrimSpace(args[0]) == "" {
				return fmt.Errorf("provide a session and a nonempty --use-id")
			}
			report, err := read(cmd.Context(), args[0], useID)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			}
			return renderExplanation(cmd.OutOrStdout(), report)
		},
	}
	cmd.Flags().StringVar(&useID, "use-id", "", "Exact tool-use ID from the session")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the explanation as JSON")
	return cmd
}

func sessionExplainReader(g *apcmd.Globals) explainReader {
	return func(ctx context.Context, session, useID string) (callExplanation, error) {
		b, err := g.Bundle()
		if err != nil {
			return callExplanation{}, fmt.Errorf("cannot load the Kubernetes connection; check the current context")
		}
		conn, err := memclient.Connect(ctx, b, session, "")
		if err != nil {
			return callExplanation{}, fmt.Errorf("cannot connect to session memory; check the session, namespace and memory-token access")
		}
		defer conn.Close()
		report, err := readCallExplanation(ctx, conn.Client, conn.Scope, useID)
		if err == nil {
			report.readHolds(ctx, b.Controller, b.Namespace, session)
		}
		return report, err
	}
}

func readCallExplanation(ctx context.Context, mem memory.Memory, scope memory.Scope, useID string) (callExplanation, error) {
	records, ids, complete, err := plangateaudit.ListWithIDsForExplanation(ctx, mem, scope)
	if err != nil {
		return callExplanation{}, fmt.Errorf("cannot read Plan Gate history; check session memory access")
	}
	evidence, err := approval.EvidenceByToolCall(ctx, mem, scope, useID)
	if err != nil {
		return callExplanation{}, fmt.Errorf("cannot read linked approval evidence; check session memory access")
	}
	report, err := plangate.ExplainHistory(ctx, records, useID, complete)
	if err != nil {
		return callExplanation{}, err
	}
	if evidence.Request == "unknown" || evidence.Outcome == "unknown" {
		report.Limitations = append(report.Limitations, "linked_approval_evidence_unverified")
	}
	if evidence.Outcome == "approved" || evidence.Outcome == "denied" {
		report.Limitations = append(report.Limitations, "linked_outcome_order_relative_to_gate_unverified")
	}
	status := evidence.Outcome
	if status == "no_record" {
		switch evidence.Request {
		case "recorded":
			status = "pending"
		case "unknown":
			status = "unknown"
		}
	}
	result := callExplanation{Explanation: report, ToolApproval: evidence, ToolApprovalStatus: status,
		ToolApprovalAttribution: "unverified", Holds: []hold.Observation{}, HoldReadStatus: "not_checked", ToolExecution: "unverified"}
	if complete {
		for i, row := range records {
			if row.UseID == useID && row.Event == report.GateEvent &&
				(row.Event != plangateaudit.EventGateAllowed || row.Handle != "") {
				result.auditEntry = ids[i]
				break
			}
		}
	}
	return result, nil
}

func (r *callExplanation) readHolds(ctx context.Context, reader client.Reader, namespace, sessionName string) {
	r.HoldReadStatus = "unavailable"
	var session v1.AgentSession
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: sessionName}, &session); err != nil || session.UID == "" {
		return
	}
	var holds v1.SessionHoldList
	if err := reader.List(ctx, &holds, client.InNamespace(namespace)); err != nil {
		return
	}
	r.HoldReadStatus = "visible_holds_checked"
	for i := range holds.Items {
		h := &holds.Items[i]
		if h.Namespace != namespace || (h.Spec.SessionRef.Namespace != "" && h.Spec.SessionRef.Namespace != namespace) {
			continue
		}
		direct := h.Spec.SessionRef.Name == sessionName
		owned := false
		for _, owner := range h.OwnerReferences {
			if owner.Kind == "AgentSession" && owner.Name == h.Spec.SessionRef.Name && owner.UID != "" &&
				(!direct || owner.UID == session.UID) {
				owned = true
				break
			}
		}
		if !owned {
			if direct {
				r.Limitations = append(r.Limitations, "hold_session_identity_unverified")
			}
			continue
		}
		observation, related := hold.ExplainObserved(h, namespace+"/"+sessionName, r.auditEntry)
		if direct || related {
			r.Holds = append(r.Holds, observation)
		}
	}
	sort.Slice(r.Holds, func(i, j int) bool { return r.Holds[i].Name < r.Holds[j].Name })
}

func renderExplanation(out io.Writer, r callExplanation) error {
	var text strings.Builder
	fmt.Fprintf(&text, "Tool-use ID %q\nGate event %s (%s, %s)\n", r.UseID, r.GateEvent, r.Mode, r.GateOutcome)
	if r.PlanDigest != "" {
		fmt.Fprintf(&text, "Active plan %s\n", r.PlanDigest)
	}
	if r.PhaseIndex != nil {
		fmt.Fprintf(&text, "Recorded phase %d\n", *r.PhaseIndex)
	}
	if r.InPlan != nil {
		fmt.Fprintf(&text, "Handle in declared plan phase %t\n", *r.InPlan)
	}
	if r.InActiveCeiling != nil {
		fmt.Fprintf(&text, "Handle in effective phase ceiling %t\n", *r.InActiveCeiling)
	}
	if r.BudgetExhausted != nil {
		fmt.Fprintf(&text, "Budget exhausted before event %t\n", *r.BudgetExhausted)
	}
	fmt.Fprintf(&text, "Linked request %s\nLinked outcome %s\nTool-call approval status %s\nPhase coverage %s\n",
		r.ToolApproval.Request, r.ToolApproval.Outcome, r.ToolApprovalStatus, r.PhaseCoverage)
	fmt.Fprintf(&text, "Linked approval attribution %s\n", r.ToolApprovalAttribution)
	for _, grant := range r.Grants {
		fmt.Fprintf(&text, "  %s %s %s", grant.Ref, grant.Source, grant.PlanDigest)
		if grant.Fixed {
			text.WriteString(" (held fixed)")
		}
		text.WriteByte('\n')
	}
	fmt.Fprintf(&text, "Grant-record sufficiency with other history held fixed, complete %t (%d candidate grants)\n",
		r.Analysis.Complete, r.Analysis.CandidateCount)
	for _, set := range r.Analysis.MinimalSets {
		fmt.Fprintf(&text, "  Sufficient set [%s]\n", strings.Join(set, ", "))
	}
	for _, removal := range r.Analysis.Without {
		fmt.Fprintf(&text, "  Without %s %s\n", removal.Grant, removal.Coverage)
	}
	if r.Analysis.Complete && len(r.Analysis.NecessaryGrants) > 0 {
		fmt.Fprintf(&text, "  Necessary for phase coverage [%s]\n", strings.Join(r.Analysis.NecessaryGrants, ", "))
	}
	for _, limitation := range r.Limitations {
		fmt.Fprintf(&text, "Limitation %s\n", limitation)
	}
	fmt.Fprintf(&text, "Tool execution %s\nSessionHold lookup %s\n", r.ToolExecution, r.HoldReadStatus)
	for _, observed := range r.Holds {
		fmt.Fprintf(&text, "  Hold %s (%s, %s) call relation %s\n", observed.Name, observed.Source, observed.Phase, observed.CallRelation)
		if observed.Replay != nil {
			replay := observed.Replay
			fmt.Fprintf(&text, "    Denial streak %d, threshold %d, closure %d, trigger %s\n",
				replay.Streak, replay.Threshold, replay.ClosureSize, replay.Trigger)
			fmt.Fprintf(&text, "    Fixed-history replay complete %t\n", replay.Complete)
			for _, set := range replay.MinimalSets {
				fmt.Fprintf(&text, "    Sufficient denial set [%s]\n", strings.Join(set, ", "))
			}
		}
		if observed.Limitation != "" {
			fmt.Fprintf(&text, "    Limitation %s\n", observed.Limitation)
		}
	}
	_, err := io.WriteString(out, text.String())
	return err
}
