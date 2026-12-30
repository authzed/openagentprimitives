package actionreview

import (
	"sync"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/models"
	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/judge"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/settings"
)

// Table is a session's reviewable browser tools, by name, each with the model
// that reviews its actions. Browser toolboxes can be synthesized again
// mid-session (a recreated browser pod), so it is updated in place and read on
// every call.
type Table struct {
	provider llm.Provider
	// settings are the session's resolved settings: its model and provider,
	// the operator's default review model for that provider, and the model
	// limits a review model must pass. nil means none were resolved.
	settings *spiceboxv1alpha1.EffectiveSettings
	// routing is the session's OpenRouter provider policy, narrowed to what
	// binds every request (see reviewRouting); nil for none.
	routing *llm.OpenRouterRouting

	mu      sync.RWMutex
	targets map[string]Target
}

// NewTable returns a Table whose judges ask provider, the session's own model
// provider, with the session's resolved settings eff choosing the review
// model (settings.BrowserActionReviewModel) and its OpenRouter routing
// policy routing applied to every review call. A nil provider means no model
// is available: every action the deterministic judge does not clear is put
// to a person.
func NewTable(provider llm.Provider, eff *spiceboxv1alpha1.EffectiveSettings, routing *llm.OpenRouterRouting) *Table {
	return &Table{provider: provider, settings: eff, routing: reviewRouting(routing), targets: map[string]Target{}}
}

// reviewRouting keeps the provider preferences of the session's OpenRouter
// routing (sort, order, only, ignore, fallbacks, required parameters, data
// collection, price caps): they say where any request of this session may be
// sent, and a review call carries the page URL, element text and the values
// being typed. It also keeps the allowed-models list: with no review model
// configured the session's own model reviews, and when that is the auto
// router the list is what keeps a review off a model the session's policy
// excludes. For any other review model OpenRouter ignores it. It drops the
// fallback model list and the cost/quality hint, which choose models for the
// main turn, not where a request may go.
func reviewRouting(r *llm.OpenRouterRouting) *llm.OpenRouterRouting {
	if r == nil {
		return nil
	}
	out := *r
	out.Models = nil
	out.CostQualityTradeoff = nil
	return &out
}

// Add registers a toolbox's tools. Every reviewable one is made to require
// review, so none of its acting calls can run without one.
func (t *Table) Add(review *spiceboxv1alpha1.BrowserActionReview, tools []agenttool.Tool) {
	j := t.judgeFor(review)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tl := range tools {
		rv, ok := tl.(browser.ReviewableAction)
		if !ok {
			continue
		}
		rv.RequireReview()
		t.targets[tl.Name()] = Target{Tool: rv, Judge: j}
	}
}

// Lookup is Hook.Lookup.
func (t *Table) Lookup(name string) (Target, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	tg, ok := t.targets[name]
	return tg, ok
}

// Hook returns the review hook over this table.
func (t *Table) Hook() *Hook { return &Hook{Lookup: t.Lookup} }

// judgeFor resolves the reviewing model with settings.BrowserActionReviewModel,
// the same resolution the BrowserToolbox controller reports on. No provider or
// no model means no judge (a nil interface, so the hook asks a person).
func (t *Table) judgeFor(review *spiceboxv1alpha1.BrowserActionReview) Judge {
	if t.provider == nil {
		return nil
	}
	model, _, ok := t.resolve(review)
	if !ok {
		return nil
	}
	return judge.LLM{Provider: t.provider, Model: model, Routing: t.routing}
}

func (t *Table) resolve(review *spiceboxv1alpha1.BrowserActionReview) (string, models.Source, bool) {
	own := ""
	if review != nil {
		own = review.Model
	}
	return settings.BrowserActionReviewModel(own, t.settings)
}

// ModelFor reports the model a toolbox's actions are reviewed with, "" for
// none, and where it came from (models.SourceSession when no review model is
// set or permitted and the session's own model reviews). For logs and tests.
func (t *Table) ModelFor(review *spiceboxv1alpha1.BrowserActionReview) (string, models.Source) {
	if t.provider == nil {
		return "", ""
	}
	model, src, ok := t.resolve(review)
	if !ok {
		return "", ""
	}
	return model, src
}
