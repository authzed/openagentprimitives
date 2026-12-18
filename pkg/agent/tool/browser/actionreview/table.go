package actionreview

import (
	"sync"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/models"
	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/judge"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// Table is a session's reviewable browser tools, by name, each with the model
// that reviews its actions. Browser toolboxes can be synthesized again
// mid-session (a recreated browser pod), so it is updated in place and read on
// every call.
type Table struct {
	provider     llm.Provider
	providerName string
	// defaultModel is the operator's default review model
	// (EffectiveAuthz.BrowserActionReviewModel); "" for none.
	defaultModel string

	mu      sync.RWMutex
	targets map[string]Target
}

// NewTable returns a Table whose judges ask provider, the session's own model
// provider (providerName is its registry name, for its fast model).
// defaultModel is the operator's default review model from the session's
// effective settings, used when a toolbox names none. A nil provider means no
// model is available: every action the deterministic judge does not clear is
// put to a person.
func NewTable(provider llm.Provider, providerName, defaultModel string) *Table {
	return &Table{provider: provider, providerName: providerName, defaultModel: defaultModel, targets: map[string]Target{}}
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

// judgeFor resolves the reviewing model: the toolbox's own setting, else the
// operator's default, else the provider's fast model (models.Resolve, the same
// resolution the BrowserToolbox controller reports on). No provider or no model
// means no judge (a nil interface, so the hook asks a person).
func (t *Table) judgeFor(review *spiceboxv1alpha1.BrowserActionReview) Judge {
	if t.provider == nil {
		return nil
	}
	own := ""
	if review != nil {
		own = review.Model
	}
	model, ok := models.Resolve(own, t.defaultModel, t.providerName, models.TierFast)
	if !ok {
		return nil
	}
	return judge.LLM{Provider: t.provider, Model: model}
}

// ModelFor reports the model a toolbox's actions are reviewed with, "" for
// none. For logs and tests.
func (t *Table) ModelFor(review *spiceboxv1alpha1.BrowserActionReview) string {
	if j, ok := t.judgeFor(review).(judge.LLM); ok {
		return j.Model
	}
	return ""
}
