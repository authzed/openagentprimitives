package runner

import (
	"fmt"
	"time"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// BudgetExtensionOfferFor is the extra run-time this session may ask its owners
// for on reaching maxDuration: the operator's offer, or 0 (never ask) when the
// session has no conversation that a person reads. A kind the predicate cannot
// answer for is 0 plus an error for the caller to log.
//
// Exported because the e2e harness builds its own Loop and must gate the offer
// exactly as internal/cmd/runner does.
func BudgetExtensionOfferFor(
	sess *spiceboxv1alpha1.AgentSession,
	channelAttached, local bool,
	deliversToHuman func(kind string) (bool, error),
) (time.Duration, error) {
	offer := sess.Status.BudgetExtensionOffer
	binding := spiceboxv1alpha1.OutboundBinding(sess)
	if offer == nil || offer.Duration <= 0 || !channelAttached || local || binding == nil {
		return 0, nil
	}
	human, err := deliversToHuman(binding.Kind)
	if err != nil {
		return 0, fmt.Errorf("does a person read this session's channel: %w", err)
	}
	if !human {
		return 0, nil
	}
	return offer.Duration, nil
}
