// pkg/channels/channelsd/pipeline/budget_extension_interaction.go
//
// The bound decision handler for the budget_extension interaction category —
// the "Extend / Stop" prompt a session raises when it has used its
// budget.maxDuration and parks in AwaitingBudgetExtension.
//
// Standing is NOT re-checked here: HandleInteractionDecision
// (interaction_decision.go) already ran the category's DeciderPolicy check
// (budget_extension = DecideApprovers → the session approve-set, fail-closed)
// before invoking this handler. Its only job is to record the answer on the
// session's status.
//
// It deliberately does NOT stamp the wake annotation. The parked session is
// still over its old cap, so a woken runner would stop again at once; only the
// operator un-parks it, after re-resolving the larger cap from the recorded
// grants.
package pipeline

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// errBudgetExtensionPauseUnfinished is shown to a clicker who beat the park, so
// it is written for them; the session and request ref are logged instead.
var errBudgetExtensionPauseUnfinished = errors.New("the agent has not finished pausing yet; try again in a moment")

// budgetExtensionClosedText resolves the card of a request the session is past
// answering.
const budgetExtensionClosedText = "This request is no longer open."

// BindBudgetExtensionHandler wires decideBudgetExtension into the interaction
// registry as the bound decision handler for categories.BudgetExtension, and
// budgetExtensionUnanswered as what its prompt resolves to with no decision.
// Called once at channelsd process start (internal/cmd/channelsd/main.go) and
// by the e2e harness.
func BindBudgetExtensionHandler(p *Pipeline) {
	channelinteractions.Bind(categories.BudgetExtension, p.decideBudgetExtension)
	channelinteractions.BindUnanswered(categories.BudgetExtension, budgetExtensionUnanswered)
}

// decideBudgetExtension records an approver's answer to the session's current
// extension request in status.budgetExtensions, at most once per request. Every
// check is made against the session as it is at the write
// (updateApprovalStatus), so of two clicks racing only one appends. In order:
//
//  1. A request already answered is answered with what was recorded, whatever
//     the session has done since: an owner clicking again after the operator
//     un-parked it sees the true result.
//  2. A terminal session is past extending: expired.
//  3. A click on the ask after the last one counted is an error, which leaves
//     the card up to be clicked again. The runner publishes the prompt, then
//     appends to the lifecycle log, then writes the phase and the ask counter.
//     The operator projects the phase from that log, so the session can read as
//     parked, or not, while the counter is still one behind.
//  4. Any other request that is not open — the park is over, or the ref is not
//     the current one — is expired. A session on hold, or waiting on a
//     credential, is still parked underneath: its answer is recorded, and the
//     operator acts on it once the interruption is over.
//
// An expired outcome writes nothing here and resolves the card for good.
func (p *Pipeline) decideBudgetExtension(ctx context.Context, d channelinteractions.Decision) (channelinteractions.Outcome, error) {
	ns, name, ref := d.Session.Namespace, d.Session.Name, d.Payload.RequestRef
	// Derived from the same fields the decision pipe checked standing on, so
	// the recorded decider is the one that was authorized. A surface-supplied
	// Subject is deliberately not read.
	dec := d.Payload.Decider
	decider, err := identity.FromExternal(dec.Kind, dec.TeamScope, dec.ExternalID, dec.Email).Canonical()
	if err != nil {
		return channelinteractions.Outcome{}, fmt.Errorf("budget_extension decision: canonical decider (session %s/%s, requestRef %q): %w", ns, name, ref, err)
	}

	var out channelinteractions.Outcome
	writeCtx := log.IntoContext(ctx, log.FromContext(ctx).WithValues("requestRef", ref))
	if _, err := updateApprovalStatus(writeCtx, p.K8s, client.ObjectKey{Namespace: ns, Name: name}, func(sess *spiceboxv1alpha1.AgentSession) error {
		if recorded := spiceboxv1alpha1.BudgetExtensionDecisionFor(sess, ref); recorded != nil {
			out = budgetExtensionOutcome(*recorded)
			return nil
		}
		phase := sess.Status.Phase
		terminal := phase == spiceboxv1alpha1.AgentSessionPhaseSucceeded || phase == spiceboxv1alpha1.AgentSessionPhaseFailed
		if !terminal && ref == nextBudgetExtensionRequestRef(sess) {
			log.FromContext(writeCtx).Info("budget_extension decision: the session has not finished parking; nothing recorded",
				"session", ns+"/"+name, "phase", phase, "currentRequestRef", spiceboxv1alpha1.BudgetExtensionRequestRef(sess))
			return errBudgetExtensionPauseUnfinished
		}
		open := phase == spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension || spiceboxv1alpha1.BudgetExtensionOpen(sess)
		if terminal || !open || ref != spiceboxv1alpha1.BudgetExtensionRequestRef(sess) {
			log.FromContext(writeCtx).Info("budget_extension decision: request is no longer open; nothing recorded",
				"session", ns+"/"+name, "phase", phase, "currentRequestRef", spiceboxv1alpha1.BudgetExtensionRequestRef(sess))
			out = channelinteractions.Outcome{Result: channelevents.OutcomeExpired, OutcomeText: budgetExtensionClosedText}
			return nil
		}
		decision := spiceboxv1alpha1.BudgetExtensionDecision{
			RequestRef: ref,
			DecidedBy:  decider.String(),
			DecidedAt:  metav1.NewTime(p.Now()),
		}
		switch d.Payload.ActionID {
		case "extend":
			offer := sess.Status.BudgetExtensionOffer
			if offer == nil || offer.Duration <= 0 {
				return fmt.Errorf("session has no budget extension offer to grant")
			}
			decision.Outcome, decision.Amount = spiceboxv1alpha1.BudgetExtensionGranted, *offer
		case "stop":
			decision.Outcome = spiceboxv1alpha1.BudgetExtensionDeclined
		default:
			return fmt.Errorf("unknown action %q", d.Payload.ActionID)
		}
		sess.Status.BudgetExtensions = append(sess.Status.BudgetExtensions, decision)
		out = budgetExtensionOutcome(decision)
		return nil
	}); err != nil {
		if errors.Is(err, errBudgetExtensionPauseUnfinished) {
			// Unwrapped: the surface shows the clicker this text as it is.
			return channelinteractions.Outcome{}, err
		}
		return channelinteractions.Outcome{}, fmt.Errorf("budget_extension decision: record (session %s/%s, requestRef %q): %w", ns, name, ref, err)
	}
	return out, nil
}

// nextBudgetExtensionRequestRef is the ref of the ask after the last one
// recorded on the session: the one a runner has published but not yet counted.
func nextBudgetExtensionRequestRef(sess *spiceboxv1alpha1.AgentSession) string {
	next := *sess
	next.Status.BudgetExtensionAsks++
	return spiceboxv1alpha1.BudgetExtensionRequestRef(&next)
}

// budgetExtensionOutcome is what a recorded decision resolves its card to. The
// text does not name the decider: surfaces append that themselves.
func budgetExtensionOutcome(d spiceboxv1alpha1.BudgetExtensionDecision) channelinteractions.Outcome {
	if d.Outcome == spiceboxv1alpha1.BudgetExtensionGranted {
		return channelinteractions.Outcome{
			Result:      channelevents.OutcomeApproved,
			OutcomeText: "Extended by " + spiceboxv1alpha1.FormatBudgetDuration(d.Amount.Duration),
		}
	}
	return channelinteractions.Outcome{Result: channelevents.OutcomeDenied, OutcomeText: "Stopped"}
}

// budgetExtensionUnanswered is what the prompt resolves to once its session has
// ended. The runner exited after asking, so nothing else reports the timeout.
// The owners are said not to have answered only when the operator gave up at the
// deadline; a request that never reached them ends the session over budget too.
func budgetExtensionUnanswered(sess *spiceboxv1alpha1.AgentSession, requestRef string) (string, bool) {
	if spiceboxv1alpha1.BudgetExtensionDecisionFor(sess, requestRef) != nil {
		return "", false
	}
	parked := meta.FindStatusCondition(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
	if sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhaseFailed &&
		parked != nil && parked.Reason == spiceboxv1alpha1.ReasonBudgetExtensionTimedOut {
		return "No owner answered in time.", true
	}
	return budgetExtensionClosedText, true
}
