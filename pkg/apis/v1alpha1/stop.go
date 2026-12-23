package v1alpha1

import "slices"

// DefaultStopPhrases are the stop messages a class gets when it does not set
// spec.stop: the word, and the stop-sign emoji both as the character and as
// the shortcode chat surfaces commonly send in its place.
var DefaultStopPhrases = []string{"stop", "🛑", ":octagonal_sign:"}

// EffectiveStopPhrases returns the messages that stop this class's work: the
// defaults when spec.stop is absent, its phrases when present (empty means
// stopping is off). Always a fresh slice.
func (s *AgentClassSpec) EffectiveStopPhrases() []string {
	if s == nil || s.Stop == nil {
		return slices.Clone(DefaultStopPhrases)
	}
	return slices.Clone(s.Stop.Phrases)
}
