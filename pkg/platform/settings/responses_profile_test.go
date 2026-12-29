package settings

import (
	"testing"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveAdministratorResponsesProfile(t *testing.T) {
	profile := &v1.OpenAIResponsesConfig{AccessPrograms: map[string]string{"tier": "approved-profile"}}
	entry := v1.ModelCatalogEntry{Name: "test-model", Provider: "openai",
		TokenRef:        &v1.NamespacedSecretKeyRef{Namespace: "system", Name: "test-key", Key: "token"},
		OpenAIResponses: profile}
	entries := []v1.ModelCatalogEntry{entry}
	class := &v1.ModelConfig{FromCatalog: "test-model", OpenAIResponses: profile.DeepCopy()}
	got, violations := Resolve(Inputs{Cluster: &v1.SettingsSpec{ModelCatalog: &entries}, ClassModel: class, ForSession: true})
	require.Empty(t, violations)
	require.NotNil(t, got.Model.OpenAIResponses)
	assert.Equal(t, profile.AccessPrograms, got.Model.OpenAIResponses.AccessPrograms)
	assert.Equal(t, profile.AccessPrograms, got.ToStatus().Model.OpenAIResponses.AccessPrograms)
	got.Model.OpenAIResponses.AccessPrograms["tier"] = "mutated"
	assert.Equal(t, "approved-profile", profile.AccessPrograms["tier"])

	class.OpenAIResponses = &v1.OpenAIResponsesConfig{AccessPrograms: map[string]string{"tier": "different"}}
	_, violations = Resolve(Inputs{Cluster: &v1.SettingsSpec{ModelCatalog: &entries}, ClassModel: class, ForSession: true})
	require.Condition(t, func() bool {
		for _, violation := range violations {
			if violation.Fatal && violation.Reason == ReasonModelAccessProgramInvalid {
				return true
			}
		}
		return false
	})

	entry.Provider = "anthropic"
	entries = []v1.ModelCatalogEntry{entry}
	_, violations = Resolve(Inputs{Cluster: &v1.SettingsSpec{ModelCatalog: &entries}, ClassModel: &v1.ModelConfig{FromCatalog: "test-model"}, ForSession: true})
	require.Condition(t, func() bool {
		for _, violation := range violations {
			if violation.Fatal && violation.Reason == ReasonModelAccessProgramInvalid {
				return true
			}
		}
		return false
	})
}
