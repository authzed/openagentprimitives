// Package actionreview is the pipeline hook that reviews a browser action
// before it runs and, when the review says so, asks a person to approve it.
//
// It runs after every authorization gate (hooks.OrderBrowserActionReview), so
// an action that is not allowed at all is never put to a person. For an
// acting browser call it:
//
//  1. reads what the action would do on the page as it is now
//     (browser.ReviewableAction.ReviewFacts) and records that, against the
//     call's id, as what was reviewed — the tool refuses to act if the page no
//     longer matches when it runs;
//  2. lets the deterministic judge clear what plainly changes nothing;
//  3. asks the LLM judge about the rest. "proceed" lets the call run; "ask",
//     an unavailable or misconfigured model, and any answer out of form all
//     raise a browser_action approval for this one call, which the executor
//     publishes and waits on like any other. An approval lets only this call
//     run and leaves nothing behind.
package actionreview

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"time"

	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/judge"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// AskKind is the ApprovalAsk.Kind this hook raises: the browser_action
// category, whose card the runner host builds.
const AskKind = categories.BrowserAction

// Judge answers whether an action needs a person (judge.LLM in production).
type Judge interface {
	Judge(ctx context.Context, a judge.Action, page judge.PageContext) (judge.Decision, string, error)
}

// Target is a reviewable browser tool and the model that reviews its actions.
type Target struct {
	Tool browser.ReviewableAction
	// Judge is the model reviewer for this tool's toolbox; nil means none is
	// available, and every action the deterministic judge does not clear is
	// put to a person.
	Judge Judge
}

// Hook is the browser action review.
type Hook struct {
	// Lookup returns the review target for a tool name, ok=false for any tool
	// that is not a reviewable browser tool.
	Lookup func(toolName string) (Target, bool)
	// JudgeTimeout bounds one model review; 0 means 20s.
	JudgeTimeout time.Duration
	// Timeout bounds how long an ask waits for a person; it is stamped on
	// every ask so the call stops waiting when the card expires. The runner
	// sets it to the class's approval timeout. 0 leaves the executor default.
	Timeout time.Duration
	// OnTimeout is stamped on every ask.
	OnTimeout pipeline.TimeoutPolicy
	// OnNoApprovers is stamped on every ask: what happens when nobody can
	// approve the action (a headless session).
	OnNoApprovers pipeline.NoApproversPolicy
	Logger        *slog.Logger
}

// Name implements pipeline.Hook.
func (*Hook) Name() string { return "browser_action_review" }

// Points implements pipeline.Hook.
func (*Hook) Points() []pipeline.Point { return []pipeline.Point{pipeline.PreToolCall} }

// Eval implements pipeline.Hook.
func (h *Hook) Eval(ctx context.Context, in pipeline.Input) pipeline.Decision {
	if in.Tool == nil || h.Lookup == nil {
		return pipeline.Decision{}
	}
	target, ok := h.Lookup(in.Tool.Name)
	if !ok || target.Tool == nil {
		return pipeline.Decision{}
	}
	rv := target.Tool
	logger := h.logger().With("tool", in.Tool.Name, "callID", in.Tool.UseID)
	facts, acting, err := rv.ReviewFacts(ctx, in.Tool.Args)
	if !acting {
		return pipeline.Decision{}
	}
	if err != nil {
		// The action cannot be described, so it cannot be reviewed, and the
		// tool would refuse it anyway. Say why rather than ask about nothing.
		logger.Info("browser action review: could not read the action's target; refusing", "err", err.Error())
		return pipeline.Decision{Verdict: pipeline.Deny, Reason: "the browser action could not be reviewed: " + err.Error()}
	}
	if in.Tool.UseID == "" {
		logger.Info("browser action review: no call id to bind the review to; refusing")
		return pipeline.Decision{Verdict: pipeline.Deny, Reason: "the browser action could not be reviewed"}
	}
	// Recorded before any decision: whatever is decided below is about the
	// page as it is now, and the tool holds the call to it.
	rv.ExpectReviewed(in.Tool.UseID, facts)

	a := toJudgeAction(facts)
	if v, err := judge.NewDeterministic().Classify(ctx, a, judge.PageContext{}); err == nil && v.Tier != judge.TierMutate {
		h.audit(logger, "cleared", "deterministic", v.Rationale, facts)
		return pipeline.Decision{Audit: []pipeline.AuditRecord{record(in.Tool.Name, "cleared", "deterministic", v.Rationale, facts)}}
	}

	decision, reason, by := h.modelReview(ctx, logger, target.Judge, a, facts)
	if decision == judge.DecisionProceed {
		h.audit(logger, "cleared", by, reason, facts)
		return pipeline.Decision{Audit: []pipeline.AuditRecord{record(in.Tool.Name, "cleared", by, reason, facts)}}
	}
	h.audit(logger, "asked", by, reason, facts)
	return pipeline.Decision{
		Audit: []pipeline.AuditRecord{record(in.Tool.Name, "asked", by, reason, facts)},
		Approval: &pipeline.ApprovalAsk{
			Kind:          AskKind,
			Summary:       "Approve a browser action on " + facts.Host,
			Timeout:       h.Timeout,
			OnTimeout:     h.OnTimeout,
			OnNoApprovers: h.OnNoApprovers,
			Payload: map[string]any{
				"tool":   in.Tool.Name,
				"facts":  facts,
				"reason": reason,
				"by":     by,
			},
		},
	}
}

// modelReview asks the LLM judge. Every failure is an ask, with the reason a
// person sees saying the review could not be completed.
func (h *Hook) modelReview(ctx context.Context, logger *slog.Logger, j Judge, a judge.Action, facts browser.ActionFacts) (judge.Decision, string, string) {
	if j == nil {
		logger.Info("browser action review: no review model available; asking a person")
		return judge.DecisionAsk, "No review model is available for this agent, so a person is asked.", "unavailable"
	}
	timeout := h.JudgeTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	jctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d, reason, err := j.Judge(jctx, a, judge.PageContext{URLPath: pathOf(facts.PageURL)})
	if err != nil {
		if errors.Is(err, judge.ErrUnparseable) {
			logger.Info("browser action review: the model's answer was not in the required form; asking a person", "err", err.Error())
			return judge.DecisionAsk, "The automatic review did not give a usable answer, so a person is asked.", "unparseable"
		}
		logger.Info("browser action review: the review model could not be reached; asking a person", "err", err.Error())
		return judge.DecisionAsk, "The automatic review could not be completed, so a person is asked.", "unavailable"
	}
	return d, reason, "model"
}

func (h *Hook) audit(logger *slog.Logger, outcome, by, reason string, f browser.ActionFacts) {
	logger.Info("browser action review", "outcome", outcome, "by", by, "op", f.Op, "host", f.Host, "reason", reason)
}

func (h *Hook) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func record(tool, outcome, by, reason string, f browser.ActionFacts) pipeline.AuditRecord {
	return pipeline.AuditRecord{Kind: "browser_action_review", Fields: map[string]any{
		"tool": tool, "outcome": outcome, "by": by, "reason": reason, "op": f.Op, "host": f.Host, "role": f.Role,
	}}
}

func toJudgeAction(f browser.ActionFacts) judge.Action {
	return judge.Action{
		Op: f.Op, Role: f.Role, Text: f.Text, FormAction: f.FormAction, Container: f.Container,
		Host: f.Host, PageURL: f.PageURL, Submits: f.Submits, FormHasSubmit: f.FormHasSubmit,
		InsideControl: f.InsideControl, PlainLink: f.PlainLink, Value: f.Value, Key: f.Key,
	}
}

func pathOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Path
}
