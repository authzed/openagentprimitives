package settings

import (
	"github.com/authzed/openagentprimitives/pkg/agent/llm/models"
	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// BrowserActionReviewModel picks the model that reviews browser actions in a
// session whose resolved settings are eff: the first of own (a
// BrowserToolbox's spec.actionReview.model), the operator default for the
// session's provider, and that provider's fast model that deniedModels and
// the model catalog permit, else the session's own model. It is the one
// resolution the runner's review table and the BrowserToolbox controller's
// ReviewModelResolved condition both use, so the condition says what the
// runner does. ok is false only when eff names no model at all.
func BrowserActionReviewModel(own string, eff *v1.EffectiveSettings) (string, models.Source, bool) {
	if eff == nil {
		return "", "", false
	}
	var limits models.Limits
	if l := eff.ModelLimits; l != nil {
		limits = models.Limits{Denied: l.DeniedModels, Catalog: l.Catalog, Allowed: l.CatalogModels}
	}
	return models.Resolve(own, eff.Authz.BrowserActionReviewModel, eff.Model.Provider, eff.Model.Name, models.TierFast, limits)
}
