package v1alpha1_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesProfileInGeneratedSchemas(t *testing.T) {
	for _, resource := range []string{"agentclasses", "agentsessions"} {
		t.Run(resource, func(t *testing.T) {
			crd := loadCRD(t, resource)
			require.NotEmpty(t, crd.Spec.Versions)
			root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties
			model := root["status"].Properties["effectiveSettings"].Properties["model"].Properties
			profile, ok := model["openAIResponses"]
			require.True(t, ok, "effective status must preserve provider request profile")
			assert.Equal(t, "object", profile.Type)
			assert.Equal(t, "object", profile.Properties["accessPrograms"].Type)
			if resource == "agentclasses" {
				_, ok = root["spec"].Properties["model"].Properties["openAIResponses"]
				assert.True(t, ok, "class request must survive apiserver pruning")
			}
		})
	}
}
