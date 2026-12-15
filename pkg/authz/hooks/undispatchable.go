package hooks

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// UndispatchableCall is the PreToolCall hook that refuses a call its own tool
// says can never be dispatched (ToolCallAuthzDeps.RefuseCall) — a sandbox
// subcommand the toolspec excludes, or an argv naming no subcommand.
//
// # Why it is its own hook, and where it sits
//
// Dispatch refuses such a call anyway. The point of refusing it here is ORDER:
// every gate between this hook and dispatch acts on the call as though it could
// run. The plan gate resolves a handle for it from the tool's per-call
// permission, which does not consult the toolspec, records it against the plan,
// and can raise a phase or amendment card for it. Tool-call authorization can
// raise an approval card for it, and where the checked type has no standing,
// dead-end in an approval nobody can be routed. The executor publishes a hook's
// ask before the next hook runs, so refusing inside either of those gates is
// already too late for the one ahead of it.
//
// So the refusal is one hook, ahead of all of them (OrderUndispatchableCall),
// rather than a check repeated in each. A gate that sits behind it never sees a
// call the toolspec makes unrunnable — which is the property the AgentClass
// controller relies on at admission when it declines to hold an excluded
// subcommand's check against a class.
//
// # What a refusal is
//
// A plain Deny, in every tool-call mode. It is deliberately not an
// authorization denial, which permissive mode would log and let through and
// enforcing mode would turn into an ask: nothing about who is asking could make
// the call runnable. It applies under toolCalls.mode disabled too, where
// ToolCallAuthz is not registered at all but the plan gate, on its own mode,
// still is.
//
// # What is recorded
//
// One authz decision, a denial carrying the reason handed to the model and
// stamped EnforceAlways so the record cannot read as a denial permissive let
// through. The permission is resolved only to give that record its resource
// type and permission — which check the call WOULD have faced. No check runs.
// Nothing is recorded under toolCalls.mode disabled, which records no authz
// decisions, or when the permission does not resolve; both are logged.
type UndispatchableCall struct{ d ToolCallAuthzDeps }

// NewUndispatchableCall builds the hook from the same deps as ToolCallAuthz.
func NewUndispatchableCall(d ToolCallAuthzDeps) *UndispatchableCall {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &UndispatchableCall{d: d}
}

func (h *UndispatchableCall) Name() string { return "undispatchable_call" }
func (h *UndispatchableCall) Points() []pipeline.Point {
	return []pipeline.Point{pipeline.PreToolCall}
}

func (h *UndispatchableCall) Eval(ctx context.Context, in pipeline.Input) pipeline.Decision {
	if in.Tool == nil || h.d.RefuseCall == nil {
		return pipeline.Decision{}
	}
	// Arguments that do not parse are not this hook's to judge: it can say
	// nothing about a call it cannot read, so it stands aside and logs that it
	// did. Standing aside is not what lets such a call run. Dispatch refuses
	// unreadable arguments: the sandbox tool, the one tool that refuses calls
	// through this hook, decodes the same bytes when it executes and returns an
	// invalid-arguments error without running anything. ToolCallAuthz denies
	// them fail-closed as well, when it is registered — which under
	// toolCalls.mode disabled it is not, so there the tool's own decoding is
	// what stops the call.
	var argsMap map[string]any
	if len(in.Tool.Args) > 0 {
		if err := json.Unmarshal(in.Tool.Args, &argsMap); err != nil {
			h.d.Logger.Info("authz: undispatchable_call could not read tool args; not judging",
				"tool", in.Tool.Name, "toolCallsMode", h.d.Mode, "err", err.Error())
			return pipeline.Decision{}
		}
	}
	// The RAW argv, as permission resolution reads it: identifying WHICH
	// subcommand a call selects is an argv question.
	argsMap = unwrapEnvelope(argsMap)

	reason, refused := h.d.RefuseCall(in.Tool.Name, argsMap)
	if !refused {
		return pipeline.Decision{}
	}
	h.d.Logger.Info("authz: tool call can never be dispatched; refused before any gate saw it",
		"tool", in.Tool.Name, "toolCallsMode", h.d.Mode, "reason", reason)
	h.record(ctx, in, argsMap, reason)
	return pipeline.Decision{Verdict: pipeline.Deny, Reason: reason}
}

// record writes the refusal as an authz decision. See the type comment for
// what it carries and when it is skipped.
func (h *UndispatchableCall) record(ctx context.Context, in pipeline.Input, argsMap map[string]any, reason string) {
	if h.d.RecordDecision == nil || h.d.ResolvePermission == nil {
		return
	}
	if h.d.Mode == "disabled" {
		h.d.Logger.Info("authz: undispatchable call refused under toolCalls.mode disabled; that mode records no authz decisions",
			"tool", in.Tool.Name)
		return
	}
	perm, err := h.d.ResolvePermission(in.Tool.Name, argsMap)
	if err != nil {
		h.d.Logger.Info("authz: undispatchable call's permission did not resolve; the refusal is not recorded as an authz decision",
			"tool", in.Tool.Name, "err", err.Error())
		return
	}
	named := argsMap
	if h.d.NormalizeArgs != nil {
		if n := h.d.NormalizeArgs(in, argsMap); n != nil {
			named = n
		}
	}
	var inputs authz.Inputs
	if h.d.BuildInputs != nil {
		inputs = h.d.BuildInputs(in, named, perm)
	}
	h.d.RecordDecision(ctx, in.Tool.Name, perm,
		authz.Result{Outcome: authz.OutcomeDenied, Message: reason, EnforceOverride: authz.EnforceAlways}, inputs)
}

var _ pipeline.Hook = (*UndispatchableCall)(nil)
