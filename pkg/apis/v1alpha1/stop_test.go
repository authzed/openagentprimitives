package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEffectiveStopPhrases(t *testing.T) {
	cases := []struct {
		name string
		spec *AgentClassSpec
		want []string
	}{
		{"no spec.stop: the defaults", &AgentClassSpec{}, DefaultStopPhrases},
		{"phrases set: exactly those", &AgentClassSpec{Stop: &StopConfig{Phrases: []string{"halt"}}}, []string{"halt"}},
		{"empty phrases: stopping off", &AgentClassSpec{Stop: &StopConfig{Phrases: []string{}}}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.spec.EffectiveStopPhrases()
			assert.Equal(t, tc.want, got)
			if len(got) > 0 {
				got[0] = "mutated"
				assert.NotEqual(t, "mutated", tc.spec.EffectiveStopPhrases()[0], "callers get a copy")
			}
		})
	}
}
