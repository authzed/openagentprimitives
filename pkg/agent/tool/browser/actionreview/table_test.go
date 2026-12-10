package actionreview_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/actionreview"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestTable_ReviewModelChoice(t *testing.T) {
	p := fake.New(nil)
	cases := []struct {
		name     string
		provider string
		review   *spiceboxv1alpha1.BrowserActionReview
		noModel  bool
		want     string
	}{
		{name: "unset: the session provider's fast model", provider: "anthropic", want: "claude-haiku-5-5"},
		{name: "unset on openai: openai's fast model", provider: "openai", want: "gpt-5.4-mini"},
		{name: "set on the toolbox: that model", provider: "anthropic", review: &spiceboxv1alpha1.BrowserActionReview{Model: "claude-sonnet-4-6"}, want: "claude-sonnet-4-6"},
		{name: "a provider with no fast model: none, so a person is asked", provider: "openrouter", want: ""},
		{name: "an unregistered provider: none", provider: "test", want: ""},
		{name: "no provider: none", noModel: true, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tb := actionreview.NewTable(p, tc.provider)
			if tc.noModel {
				tb = actionreview.NewTable(nil, tc.provider)
			}
			assert.Equal(t, tc.want, tb.ModelFor(tc.review))
		})
	}
}
