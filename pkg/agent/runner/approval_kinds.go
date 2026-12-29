package runner

import (
	"context"
	"log/slog"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	"github.com/authzed/openagentprimitives/pkg/authz/guardian/approval"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// approvalKind is one kind of approval the runner host publishes, keyed by
// pipeline.ApprovalAsk.Kind. Every kind a hook can raise for the runner is
// registered here (registerApprovalKind, at init); the host looks the kind up
// and never branches on it. An unregistered kind is refused at publish
// (PublishApproval), so a new kind cannot reach a person without saying how it
// is built, what a decision does, and what clears its card when it expires.
type approvalKind interface {
	// build constructs the pending state and interaction envelope for ask.
	build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error)
	// afterDecision runs the kind's effect once the decision is in. deny=true
	// turns the decision into a denial (an effect the approval depended on
	// failed).
	afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) (deny bool)
	// decisionKind is the lifecycle log's name for the decision.
	decisionKind() lifecyclecore.DecisionKind
	// expiredCategory is the interaction category whose card is cleared when
	// a request of askKind expires unanswered; "" publishes nothing.
	expiredCategory(askKind string) string
	// onNoApprovers is what the executor does with an ask of this kind that
	// nobody can decide (pipeline.ErrNoApprovers at publish): halt the session,
	// or refuse just the one call.
	onNoApprovers() pipeline.NoApproversPolicy
}

var approvalKinds = map[string]approvalKind{}

// registerApprovalKind registers k for askKind. Called from init; panics on an
// empty or duplicate kind, a programmer error caught at process start.
func registerApprovalKind(askKind string, k approvalKind) {
	if askKind == "" {
		panic("runner: registerApprovalKind with an empty kind")
	}
	if _, dup := approvalKinds[askKind]; dup {
		panic("runner: approval kind registered twice: " + askKind)
	}
	approvalKinds[askKind] = k
}

// noApproversPolicyFor is the pipeline.NoApproversPolicy an ask of askKind
// carries, from its registered kind. An unregistered kind halts: it would be
// refused at publish anyway.
func noApproversPolicyFor(askKind string) pipeline.NoApproversPolicy {
	if k, ok := approvalKindFor(askKind); ok {
		return k.onNoApprovers()
	}
	return pipeline.NoApproversHalt
}

// approvalKindFor returns the registered kind, ok=false for any other.
func approvalKindFor(askKind string) (approvalKind, bool) {
	k, ok := approvalKinds[askKind]
	return k, ok
}

// registeredApprovalKinds lists the registered kinds, for tests.
func registeredApprovalKinds() []string {
	out := make([]string, 0, len(approvalKinds))
	for k := range approvalKinds {
		out = append(out, k)
	}
	return out
}

func init() {
	registerApprovalKind("tool_call", toolCallApproval{})
	registerApprovalKind("leakage_share", leakageShareApproval{})
	registerApprovalKind("content_inspection", contentInspectionApproval{})
	registerApprovalKind(categories.PlanPhase, planGateApproval{})
	registerApprovalKind(categories.PlanAmendment, planGateApproval{})
	registerApprovalKind(categories.PreconditionWaiver, preconditionWaiverApproval{})
	registerApprovalKind("preference_save", preferenceSaveApproval{})
	registerApprovalKind("login_human_step", loginHumanStepApproval{})
	registerApprovalKind(categories.BrowserAction, browserActionApproval{})
}

// toolCallApproval is the "tool_call" approval kind.
type toolCallApproval struct{}

func (toolCallApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildToolCallPending(ctx, reqID, ask)
}

func (toolCallApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionToolCall
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (toolCallApproval) onNoApprovers() pipeline.NoApproversPolicy { return pipeline.NoApproversHalt }

func (toolCallApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	toolName := ""
	if pa.toolCallPayload != nil {
		toolName = pa.toolCallPayload.toolName
	}
	if d.Approved && pa.toolCallPayload != nil {
		if effectErr := h.toolCallPostApprove(ctx, pa.toolCallPayload); effectErr != nil {
			// Grant check failed: surface as approved=false so the executor
			// Denies. Capture the underlying re-check message so dispatch can
			// surface it (the generic executor would otherwise show
			// "approval denied or timed out").
			slog.Default().Info("host: post-approve grant check failed",
				"session", h.sess.Namespace+"/"+h.sess.Name, "err", effectErr.Error())
			h.setApprovalDenyReason(effectErr.Error())
			// The ledger must state what HAPPENED, not what was clicked. The
			// human approved, but the tool call was denied — record "denied"
			// with the re-check's reason. Without this the append-only,
			// signed approval log ends at the request entry with no outcome,
			// while DecisionResolved above says Approved=true: an audit that
			// reads as an allowed call that was never allowed.
			denied := d
			denied.Reason = "post-approval authorization re-check denied: " + effectErr.Error()
			h.recordApprovalOutcome(ctx, pa.toolCallPayload, denied, "denied")
			return true
		}
	}
	if !d.Approved {
		// Anti-confabulation deny framing (timeout vs explicit deny vs
		// publish error). awaitErr is nil for a delivered deny or a remote
		// timeout — a real await/publish error returned earlier as a Halt —
		// and the ctx-deadline for a local timeout that fell through above.
		// Passing it is what frames a local timeout as SYSTEM_TIMEOUT rather
		// than SYSTEM_DECISION_DENIED: nobody rejected the request.
		h.setApprovalDenyReason(approvalFailureContent(toolName, d, awaitErr))
		h.recordApprovalOutcome(ctx, pa.toolCallPayload, d, "denied")
	} else {
		h.recordApprovalOutcome(ctx, pa.toolCallPayload, d, "approved")
	}
	return false
}

func (toolCallApproval) expiredCategory(askKind string) string {
	return categories.ToolApproval
}

// leakageShareApproval is the "leakage_share" approval kind.
type leakageShareApproval struct{}

func (leakageShareApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildLeakagePending(ctx, reqID, ask)
}

func (leakageShareApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionLeakageShare
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (leakageShareApproval) onNoApprovers() pipeline.NoApproversPolicy {
	return pipeline.NoApproversHalt
}

func (leakageShareApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	if d.Approved && pa.leakagePayload != nil {
		if effectErr := h.leakagePostApprove(ctx, pa.leakagePayload); effectErr != nil {
			slog.Default().Info("host: leakage grant write failed",
				"session", h.sess.Namespace+"/"+h.sess.Name, "err", effectErr.Error())
			// Grant write failed: treat as denial.
			return true
		}
		// Audit the leakage-specific approve outcome; the executor's
		// generic approval_resolved record is a different kind.
		h.auditLeakageDecision(ctx, "leakage_approved", pa.leakagePayload, d.ApproverID)
		// Record approval so the respond-time (PreResponse) gate does NOT
		// re-prompt the approver for a resource the pre-feed gate cleared.
		if pa.leakagePayload.onApproved != nil {
			for _, t := range pa.leakagePayload.taint {
				pa.leakagePayload.onApproved(t.ResourceType, t.ResourceID)
			}
		}
	}
	if !d.Approved && pa.leakagePayload != nil {
		// Audit the leakage-specific denial.
		h.auditLeakageDecision(ctx, "leakage_denied", pa.leakagePayload, d.ApproverID)
		// Record denial so the audience hook knows not to re-prompt.
		if pa.leakagePayload.onDenied != nil {
			for _, t := range pa.leakagePayload.taint {
				pa.leakagePayload.onDenied(t.ResourceType, t.ResourceID)
			}
		}
	}
	return false
}

func (leakageShareApproval) expiredCategory(askKind string) string {
	return categories.InfoLeakage
}

// contentInspectionApproval is the "content_inspection" approval kind.
type contentInspectionApproval struct{}

func (contentInspectionApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildContentInspectionPending(ctx, reqID, ask)
}

func (contentInspectionApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionContentInspect
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (contentInspectionApproval) onNoApprovers() pipeline.NoApproversPolicy {
	return pipeline.NoApproversHalt
}

func (contentInspectionApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	// No grant-write effect: the executor uses `approved` to allow or
	// withhold the flagged tool I/O. Audit is handled by the contentguard
	// adapter's emit hook. The approved bool flows back to the executor
	// unchanged.
	return false
}

func (contentInspectionApproval) expiredCategory(askKind string) string {
	return categories.ContentInspection
}

// planGateApproval is the categories.PlanPhase, categories.PlanAmendment approval kind.
type planGateApproval struct{}

func (planGateApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildPlanGatePending(ctx, reqID, ask, ask.Kind)
}

func (planGateApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionToolCall
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (planGateApproval) onNoApprovers() pipeline.NoApproversPolicy { return pipeline.NoApproversHalt }

func (planGateApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	// No grant write: the plan gate's authority is the folded log, not a
	// SpiceDB relationship. Recording the decision IS the effect.
	h.recordPlanGateDecision(ctx, pa.planGatePayload, d.Approved, timedOut, d.Approver)
	return false
}

func (planGateApproval) expiredCategory(askKind string) string {
	// Both park (Category.Park) and carry an ExpiresAt, so a lapsed plan
	// gate strands channelsd's pending queue + AwaitingDecision surface the
	// same way. That used to be recoverable only by a click on the expired
	// card, which the outbound relay now never delivers once its deadline
	// passes in transit. Deny-only: a lapsed deadline never clears a phase.
	return askKind
}

// preconditionWaiverApproval is the categories.PreconditionWaiver approval kind.
type preconditionWaiverApproval struct{}

func (preconditionWaiverApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildPreconditionWaiverPending(ctx, reqID, ask)
}

func (preconditionWaiverApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionToolCall
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (preconditionWaiverApproval) onNoApprovers() pipeline.NoApproversPolicy {
	return pipeline.NoApproversHalt
}

func (preconditionWaiverApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	return false
}

func (preconditionWaiverApproval) expiredCategory(askKind string) string {
	// A lapsed waiver must clear the channelsd surface too, else its pending
	// queue + condition strand. Deny-only, like every other kind here: a
	// lapsed deadline never waives a fact-gated refusal.
	return categories.PreconditionWaiver
}

// preferenceSaveApproval is the "preference_save" approval kind.
type preferenceSaveApproval struct{}

func (preferenceSaveApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildPreferenceSavePending(ctx, reqID, ask)
}

func (preferenceSaveApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionToolCall
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (preferenceSaveApproval) onNoApprovers() pipeline.NoApproversPolicy {
	return pipeline.NoApproversHalt
}

func (preferenceSaveApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	// No post-approval effect runner-side, deliberately: the commit is
	// channelsd's (BindPreferenceCommitHandler / preferenceCommitHandler,
	// pkg/channels/channelsd/pipeline/preference_commit.go), keyed off the
	// Details this host published in buildPreferenceSavePending and the
	// verified decider — never anything the runner could supply
	// post-publish. approved/timedOut flow back to preferencesSaver.Save
	// unchanged, which is the whole of what this case needs to do.
	return false
}

func (preferenceSaveApproval) expiredCategory(askKind string) string {
	// Same reason as PreconditionWaiver above: without this, a lapsed
	// preference_save confirm strands channelsd's pending queue + the
	// PreferenceConfirmPending condition forever, since nothing else ever
	// tells it the deadline passed. Deny-only: a lapsed deadline never
	// commits a preference.
	return categories.UserPreferenceConfirm
}

// loginHumanStepApproval is the "login_human_step" approval kind.
type loginHumanStepApproval struct{}

func (loginHumanStepApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildLoginHumanStepPending(ctx, reqID, ask)
}

func (loginHumanStepApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionToolCall
}

// onNoApprovers: halt, the fail-closed default every kind had before the
// policy existed.
func (loginHumanStepApproval) onNoApprovers() pipeline.NoApproversPolicy {
	return pipeline.NoApproversHalt
}

func (loginHumanStepApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	// No grant-write effect: the approved bool alone tells request_human_step
	// whether the person completed the sign-in step (pure confirm, like
	// content_inspection). approved/timedOut flow back to
	// humanStepRequester.Confirm/RequestCode unchanged.
	//
	// The kind:code half additionally captures the human's typed code onto
	// this host, where RequestCode reads it back (same host, one round-trip).
	// It is a SECRET: captured only so the runner can type it into the page —
	// never returned to the model. The decision says whether a code was
	// supplied; the code itself came on its own live message and the
	// Orchestrator attached it. Supplied-but-absent means that message never
	// reached this process (it restarted, and this decision is a replay of
	// the retained resolution), and RequestCode reports the code lost.
	if d.Approved && d.ResponseSupplied {
		h.setHumanStepCode(d.Response, d.Response == "")
	}
	return false
}

func (loginHumanStepApproval) expiredCategory(askKind string) string {
	// Same reason again: a lapsed login_human_step confirm must clear
	// channelsd's pending queue + the LoginHumanStepPending condition, else
	// the browser session's card strands with live buttons. Deny-only: a
	// lapsed deadline never completes a sign-in step — request_human_step
	// returns fail-closed.
	return categories.LoginHumanStep
}

// browserActionApproval is the categories.BrowserAction approval kind.
type browserActionApproval struct{}

func (browserActionApproval) build(ctx context.Context, h *runnerHost, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	return h.buildBrowserActionPending(ctx, reqID, ask)
}

func (browserActionApproval) decisionKind() lifecyclecore.DecisionKind {
	return lifecyclecore.DecisionToolCall
}

// onNoApprovers: refuse the one action. A session with nobody who can approve
// (a headless one) used to halt at its first browser action the review did
// not clear; the action is now refused and the model is told why, while the
// session keeps every action the review does clear.
func (browserActionApproval) onNoApprovers() pipeline.NoApproversPolicy {
	return pipeline.NoApproversDeny
}

func (browserActionApproval) afterDecision(ctx context.Context, h *runnerHost, pa *pendingApproval, d approval.Decision, awaitErr error, timedOut bool) bool {
	// No grant write and nothing remembered: the approved bool lets the
	// executor run this one reviewed call, and the next action is
	// reviewed afresh.
	return false
}

func (browserActionApproval) expiredCategory(askKind string) string {
	// A lapsed browser_action ask must clear channelsd's pending queue and
	// condition too. Deny-only: a lapsed deadline never runs the action.
	return categories.BrowserAction
}
