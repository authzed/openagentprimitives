package v1alpha1

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A session that reaches budget.maxDuration parks and asks its owners for more
// time. These are the names and helpers for that exchange.
const (
	// BudgetExtensionDeadline is how long the owners have to answer an
	// extension request.
	BudgetExtensionDeadline = 24 * time.Hour

	// BudgetExtensionGranted and BudgetExtensionDeclined are the values of
	// BudgetExtensionDecision.Outcome.
	BudgetExtensionGranted  = "granted"
	BudgetExtensionDeclined = "declined"
)

// BudgetExtensionDecision is one owner's answer to one extension request.
type BudgetExtensionDecision struct {
	// RequestRef names the request answered (BudgetExtensionRequestRef).
	RequestRef string `json:"requestRef"`
	// Outcome is granted or declined.
	Outcome string `json:"outcome"`
	// Amount is the run-time added by a grant.
	// +optional
	Amount metav1.Duration `json:"amount,omitempty"`
	// DecidedBy identifies who answered.
	DecidedBy string `json:"decidedBy"`
	// DecidedAt is when they answered.
	DecidedAt metav1.Time `json:"decidedAt"`
}

// BudgetExtensionRequestRef identifies the session's current extension request.
// It changes with status.budgetExtensionAsks, so an answer to an earlier ask
// cannot be read as an answer to this one, and with the session's UID, so a
// session re-created under the same name does not find its first ask already
// resolved: the records of answered prompts outlive the session they belong to.
func BudgetExtensionRequestRef(sess *AgentSession) string {
	return fmt.Sprintf("budget-extension-%s-%s-%s-%d", sess.Namespace, sess.Name, sess.UID, sess.Status.BudgetExtensionAsks)
}

// FormatBudgetDuration renders a time budget duration for a person, to the
// minute and without the zero units of time.Duration.String: "2h", "1h30m",
// "45m". Anything positive under a minute is "less than a minute".
func FormatBudgetDuration(d time.Duration) string {
	if d > 0 && d < time.Minute {
		return "less than a minute"
	}
	s := d.Round(time.Minute).String()
	// Trimmed together with the unit before them, so that "10m" and "20h" keep
	// their zeros.
	if minutes, ok := strings.CutSuffix(s, "m0s"); ok {
		s = minutes + "m"
	}
	if hours, ok := strings.CutSuffix(s, "h0m"); ok {
		s = hours + "h"
	}
	return s
}

// GrantedBudgetExtension is the total run-time granted to the session on top of
// budget.maxDuration. The budget is cumulative, so every grant counts.
func GrantedBudgetExtension(sess *AgentSession) time.Duration {
	if sess == nil {
		return 0
	}
	var total time.Duration
	for _, d := range sess.Status.BudgetExtensions {
		if d.Outcome == BudgetExtensionGranted {
			total += d.Amount.Duration
		}
	}
	return total
}

// BudgetExtensionDecisionFor returns the recorded answer to the request named
// ref, or nil when it has not been answered.
func BudgetExtensionDecisionFor(sess *AgentSession, ref string) *BudgetExtensionDecision {
	if sess == nil {
		return nil
	}
	for i := range sess.Status.BudgetExtensions {
		if sess.Status.BudgetExtensions[i].RequestRef == ref {
			return &sess.Status.BudgetExtensions[i]
		}
	}
	return nil
}

// BudgetExtensionOpen reports whether the session's current extension request
// still stands: the runner finished parking on it and the operator has not yet
// acted on an answer or given up. It reads the runner's condition and not the
// phase, because a hold or a missing credential moves the phase of a parked
// session without ending the park.
func BudgetExtensionOpen(sess *AgentSession) bool {
	if sess == nil || sess.Status.Phase == AgentSessionPhaseSucceeded || sess.Status.Phase == AgentSessionPhaseFailed {
		return false
	}
	return meta.IsStatusConditionTrue(sess.Status.Conditions, AgentSessionConditionAwaitingBudgetExtension)
}
