package runner

import (
	"context"
	"fmt"
	"time"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

// publishBudgetExtensionRequest asks the session's approvers to extend its time
// budget by offer. Unlike the prompts in host_approval.go it registers nothing
// and waits for nothing: the runner exits after asking, and the answer reaches
// the session through its status. An error means nobody was asked, so the
// caller must not park.
func (h *runnerHost) publishBudgetExtensionRequest(ctx context.Context, ref string, used, limit, offer time.Duration, deadline time.Time) error {
	publish := h.l.InteractionRequestPublish
	if publish == nil {
		return fmt.Errorf("budget_extension request unavailable (interaction publish hook not configured)")
	}
	sessNS, sessName := h.sess.Namespace, h.sess.Name
	approveSet := "agentsession:" + sessNS + "/" + sessName + "#approve"
	approvers, err := h.resolveInteractionApprovers(ctx, approveSet, nil)
	if err != nil {
		return fmt.Errorf("resolve budget_extension approvers: %w", err)
	}
	if len(approvers) == 0 {
		return fmt.Errorf("budget_extension request has no resolvable approvers for %s", approveSet)
	}

	pl := channelevents.InteractionRequestPayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: sessNS, Name: sessName},
		Category:        categories.BudgetExtension,
		RequestRef:      ref,
		Lead:            "⏳ This agent has used its time budget",
		Body: fmt.Sprintf("Used %s of %s. It is paused and will stop on %s unless an owner extends it.",
			spiceboxv1alpha1.FormatBudgetDuration(used), spiceboxv1alpha1.FormatBudgetDuration(limit), deadline.UTC().Format("Jan 2, 15:04 MST")),
		Actions: []channelevents.InteractionAction{
			{ID: "extend", Label: "Extend by " + spiceboxv1alpha1.FormatBudgetDuration(offer), Style: channelevents.ActionStylePrimary, Kind: channelevents.ActionKindDecision},
			{ID: "stop", Label: "Stop", Style: channelevents.ActionStyleDanger, Kind: channelevents.ActionKindDecision},
		},
		Audience: channelevents.InteractionAudience{
			Scope:          channelevents.AudienceApprovers,
			Approvers:      approvers,
			PublicNote:     true,
			PublicNoteBody: "This agent has used its time budget and is paused until an owner decides whether to extend it.",
		},
		ExpiresAt: expiresAtPtr(deadline),
	}
	if err := pl.Validate(); err != nil {
		return fmt.Errorf("budget_extension request: %w", err)
	}
	env, err := channelevents.BuildEnvelope(sessNS, sessName, channelevents.KindInteractionRequest, pl)
	if err != nil {
		return fmt.Errorf("build budget_extension interaction envelope: %w", err)
	}
	if err := publish(ctx, sessNS, sessName, env); err != nil {
		return fmt.Errorf("publish budget_extension request: %w", err)
	}
	return nil
}
