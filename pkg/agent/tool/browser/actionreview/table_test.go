package actionreview_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/models"
	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/actionreview"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/judge"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/settings"
)

// resolvedSettings resolves a session on provider/model under cluster
// settings carrying reviewDefaults as defaults.authz.browserActionReviewModel,
// limits.deniedModels denied, and, when catalog is non-nil, that catalog.
func resolvedSettings(t *testing.T, provider, model string, reviewDefaults map[string]string, denied []string, catalog []spiceboxv1alpha1.ModelCatalogEntry) *spiceboxv1alpha1.EffectiveSettings {
	t.Helper()
	cluster := &spiceboxv1alpha1.SettingsSpec{
		Defaults: &spiceboxv1alpha1.SettingsDefaults{Authz: &spiceboxv1alpha1.DefaultAuthz{BrowserActionReviewModel: reviewDefaults}},
	}
	if denied != nil {
		cluster.Limits = &spiceboxv1alpha1.SettingsLimits{DeniedModels: denied}
	}
	if catalog != nil {
		cluster.ModelCatalog = &catalog
	}
	eff, _ := settings.Resolve(settings.Inputs{
		Cluster:    cluster,
		ClassModel: &spiceboxv1alpha1.ModelConfig{Provider: provider, Name: model},
	})
	st := eff.ToStatus()
	return &st
}

func TestTable_ReviewModelChoice(t *testing.T) {
	p := fake.New(nil)
	catalogEntry := func(name, provider string) spiceboxv1alpha1.ModelCatalogEntry {
		return spiceboxv1alpha1.ModelCatalogEntry{Name: name, Provider: provider,
			TokenRef: &spiceboxv1alpha1.NamespacedSecretKeyRef{Namespace: "sys", Name: "tok", Key: "k"}}
	}
	cases := []struct {
		name     string
		provider string
		model    string
		defaults map[string]string
		denied   []string
		catalog  []spiceboxv1alpha1.ModelCatalogEntry
		review   *spiceboxv1alpha1.BrowserActionReview
		noModel  bool
		want     string
		wantSrc  models.Source
	}{
		{name: "unset: the session provider's fast model", provider: "anthropic", model: "claude-opus-4-6", want: "claude-haiku-5-5", wantSrc: models.SourceTier},
		{name: "unset on openai: openai's fast model", provider: "openai", model: "gpt-5.4", want: "gpt-5.4-mini", wantSrc: models.SourceTier},
		{name: "set on the toolbox: that model", provider: "anthropic", model: "claude-opus-4-6", review: &spiceboxv1alpha1.BrowserActionReview{Model: "claude-sonnet-4-6"}, want: "claude-sonnet-4-6", wantSrc: models.SourceOwn},
		{name: "a provider with no fast model and no default: the session's own model", provider: "openrouter", model: "openrouter/auto", want: "openrouter/auto", wantSrc: models.SourceSession},
		{name: "a provider with no fast model, a default for it: the default", provider: "openrouter", model: "openrouter/auto", defaults: map[string]string{"openrouter": "anthropic/claude-haiku-4.5"}, want: "anthropic/claude-haiku-4.5", wantSrc: models.SourceDefault},
		{name: "operator default for the provider: it wins over the provider's fast model", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"anthropic": "claude-sonnet-4-6"}, want: "claude-sonnet-4-6", wantSrc: models.SourceDefault},
		{name: "a default for another provider only: not used, the provider's fast model", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"openrouter": "anthropic/claude-haiku-4.5"}, want: "claude-haiku-5-5", wantSrc: models.SourceTier},
		{name: "toolbox and operator default both set: the toolbox wins", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"anthropic": "claude-sonnet-4-6"}, review: &spiceboxv1alpha1.BrowserActionReview{Model: "claude-opus-4-6"}, want: "claude-opus-4-6", wantSrc: models.SourceOwn},
		{name: "a denied toolbox model and default: the provider's fast model", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"anthropic": "claude-sonnet-4-6"}, denied: []string{"claude-sonnet-4-6", "claude-opus-4-1"}, review: &spiceboxv1alpha1.BrowserActionReview{Model: "claude-opus-4-1"}, want: "claude-haiku-5-5", wantSrc: models.SourceTier},
		{name: "everything denied: the session's own model", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"anthropic": "claude-sonnet-4-6"}, denied: []string{"claude-sonnet-4-6", "claude-haiku-5-5"}, want: "claude-opus-4-6", wantSrc: models.SourceSession},
		{name: "a catalog without the fast model: the session's own model", provider: "anthropic", model: "claude-opus-4-6", catalog: []spiceboxv1alpha1.ModelCatalogEntry{catalogEntry("claude-opus-4-6", "anthropic")}, want: "claude-opus-4-6", wantSrc: models.SourceSession},
		{name: "a catalog with the default on the provider: the default", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"anthropic": "claude-sonnet-4-6"}, catalog: []spiceboxv1alpha1.ModelCatalogEntry{catalogEntry("claude-opus-4-6", "anthropic"), catalogEntry("claude-sonnet-4-6", "anthropic")}, want: "claude-sonnet-4-6", wantSrc: models.SourceDefault},
		{name: "a catalog listing the default under another provider: not permitted, the session's own model", provider: "anthropic", model: "claude-opus-4-6", defaults: map[string]string{"anthropic": "claude-sonnet-4-6"}, catalog: []spiceboxv1alpha1.ModelCatalogEntry{catalogEntry("claude-opus-4-6", "anthropic"), catalogEntry("claude-sonnet-4-6", "openrouter")}, want: "claude-opus-4-6", wantSrc: models.SourceSession},
		{name: "no provider: none", provider: "anthropic", model: "claude-opus-4-6", noModel: true, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eff := resolvedSettings(t, tc.provider, tc.model, tc.defaults, tc.denied, tc.catalog)
			var prov llm.Provider = p
			if tc.noModel {
				prov = nil
			}
			got, src := actionreview.NewTable(prov, eff, nil).ModelFor(tc.review)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantSrc, src)
		})
	}

	t.Run("no resolved settings: none", func(t *testing.T) {
		got, _ := actionreview.NewTable(p, nil, nil).ModelFor(nil)
		assert.Empty(t, got)
	})
}

// namedReviewable is a reviewable tool with a name; Add reads only the name.
type namedReviewable struct {
	agenttool.Tool
	*fakeTool
	name string
}

func (n namedReviewable) Name() string { return n.name }

// TestTable_ReviewCallsCarryTheProviderPolicy: the review judge sends the
// session's OpenRouter provider preferences and allowed models, without the
// main turn's fallback models and cost/quality hint.
func TestTable_ReviewCallsCarryTheProviderPolicy(t *testing.T) {
	allow := false
	tradeoff := 3.0
	routing := &llm.OpenRouterRouting{
		Models: []string{"fallback-model"}, Sort: "price", Order: []string{"a"}, Only: []string{"a", "b"},
		Ignore: []string{"c"}, AllowFallbacks: &allow, DataCollection: "deny",
		MaxPrice:      &llm.OpenRouterMaxPrice{Prompt: 1},
		AllowedModels: []string{"auto-candidate"}, CostQualityTradeoff: &tradeoff,
	}
	p := fake.New(nil)
	eff := resolvedSettings(t, "openrouter", "openrouter/auto", map[string]string{"openrouter": "anthropic/claude-haiku-4.5"}, nil, nil)
	tb := actionreview.NewTable(p, eff, routing)
	tb.Add(nil, []agenttool.Tool{namedReviewable{fakeTool: &fakeTool{}, name: "web_click"}})
	tg, ok := tb.Lookup("web_click")
	require.True(t, ok)
	j, ok := tg.Judge.(judge.LLM)
	require.True(t, ok, "a model reviews")
	require.NotNil(t, j.Routing)
	assert.Equal(t, "deny", j.Routing.DataCollection)
	assert.Equal(t, "price", j.Routing.Sort)
	assert.Equal(t, []string{"a"}, j.Routing.Order)
	assert.Equal(t, []string{"a", "b"}, j.Routing.Only)
	assert.Equal(t, []string{"c"}, j.Routing.Ignore)
	assert.Equal(t, &allow, j.Routing.AllowFallbacks)
	assert.Equal(t, &llm.OpenRouterMaxPrice{Prompt: 1}, j.Routing.MaxPrice)
	assert.Nil(t, j.Routing.Models, "the main turn's fallback models are not the reviewer's")
	assert.Equal(t, []string{"auto-candidate"}, j.Routing.AllowedModels,
		"the session's allowed models bind a review too: the auto router must not pick a model the policy excludes")
	assert.Nil(t, j.Routing.CostQualityTradeoff)
	assert.Equal(t, []string{"fallback-model"}, routing.Models, "the session's routing is not changed")

	_, _, err := j.Judge(context.Background(), judge.Action{Op: "click"}, judge.PageContext{})
	require.Error(t, err, "the fake has no scripted answer")
	reqs := p.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "deny", reqs[0].ProviderRouting.DataCollection)
	assert.Equal(t, []string{"auto-candidate"}, reqs[0].ProviderRouting.AllowedModels, "the review request carries the allowed models")
}
