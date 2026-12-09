//go:build integration

// pkg/apis/v1alpha1/agentclass_validation_test.go
//
// Integration test for the AgentClassSpec CEL validations gating
// identityMode=ask|dynamic:
//   - ask|dynamic requires spec.agentIdentity to be set.
//   - dynamic additionally requires spec.identityRecommendation.prompt.
//
// Runs against a real envtest apiserver (via pkg/controllers/testenv) so the
// assertion exercises the generated CRD's XValidation rules directly, not a
// Go-level pre-check that could drift from what's actually installed.
package v1alpha1_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// newIdentityModeClass builds a minimally-valid AgentClass (a systemPrompt is
// the only spec-required field) with the given name and identityMode, for
// exercising the ask|dynamic CEL gates in isolation.
func newIdentityModeClass(name, mode string) *v1alpha1.AgentClass {
	return &v1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.AgentClassSpec{
			SystemPrompt: v1alpha1.PromptSource{Inline: "you are an agent"},
			IdentityMode: mode,
		},
	}
}

func TestAgentClassIdentityModeCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	t.Run("ask without agentIdentity: rejected", func(t *testing.T) {
		class := newIdentityModeClass("ask-no-identity", v1alpha1.IdentityModeAsk)
		err := env.Client.Create(ctx, class)
		require.Error(t, err)
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.identityMode ask|dynamic requires spec.agentIdentity to be set")
	})

	t.Run("dynamic without agentIdentity: rejected", func(t *testing.T) {
		class := newIdentityModeClass("dynamic-no-identity", v1alpha1.IdentityModeDynamic)
		err := env.Client.Create(ctx, class)
		require.Error(t, err)
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.identityMode ask|dynamic requires spec.agentIdentity to be set")
	})

	t.Run("dynamic with agentIdentity but no identityRecommendation.prompt: rejected", func(t *testing.T) {
		class := newIdentityModeClass("dynamic-no-prompt", v1alpha1.IdentityModeDynamic)
		class.Spec.AgentIdentity = "my-identity"
		err := env.Client.Create(ctx, class)
		require.Error(t, err)
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.identityMode=dynamic requires spec.identityRecommendation.prompt")
	})

	t.Run("well-formed ask: accepted", func(t *testing.T) {
		class := newIdentityModeClass("ask-well-formed", v1alpha1.IdentityModeAsk)
		class.Spec.AgentIdentity = "my-identity"
		assert.NoError(t, env.Client.Create(ctx, class))
	})

	t.Run("well-formed dynamic: accepted", func(t *testing.T) {
		class := newIdentityModeClass("dynamic-well-formed", v1alpha1.IdentityModeDynamic)
		class.Spec.AgentIdentity = "my-identity"
		class.Spec.IdentityRecommendation = &v1alpha1.IdentityRecommendationConfig{
			Prompt: "prefer the user's own identity in single-user threads",
		}
		assert.NoError(t, env.Client.Create(ctx, class))
	})

	t.Run("static modes unaffected: agent without agentIdentity accepted", func(t *testing.T) {
		class := newIdentityModeClass("agent-mode-no-identity", v1alpha1.IdentityModeAgent)
		assert.NoError(t, env.Client.Create(ctx, class))
	})
}

// TestAgentClassDocsAdmission applies spec.docs links to a real API server.
// Admission is the generated CRD's Pattern and MaxLength alone — there is no
// webhook behind it — so this is the only place the rule a user actually meets
// is exercised, rather than the Go copy of it. Each row is also run through
// ValidateAgentClassDocs: the read-side check and admission must give the same
// answer, or a link could be storable but never shown (or the reverse).
func TestAgentClassDocsAdmission(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	const base = "https://docs.example.com/"
	cases := []struct {
		name     string
		docs     string
		accepted bool
	}{
		{name: "https link with a path: accepted", docs: "https://docs.example.com/agents/demo", accepted: true},
		{name: "https link with a port, path and fragment: accepted", docs: "https://docs.example.com:8443/agents/demo#usage", accepted: true},
		{name: "bare https host: accepted", docs: "https://docs.example.com", accepted: true},
		{name: "exactly 2048 characters: accepted", docs: base + strings.Repeat("a", v1alpha1.AgentClassDocsMaxLength-len(base)), accepted: true},

		{name: "http scheme: rejected", docs: "http://docs.example.com/agents/demo"},
		{name: "IPv4 host: rejected", docs: "https://10.0.0.1/agents/demo"},
		{name: "IPv6 host: rejected", docs: "https://[::1]/agents/demo"},
		{name: "bare single-label host: rejected", docs: "https://localhost/agents/demo"},
		{name: "query string: rejected", docs: "https://docs.example.com/agents/demo?token=abc"},
		{name: "empty query string: rejected", docs: "https://docs.example.com/agents/demo?"},
		{name: "userinfo: rejected", docs: "https://user:pass@docs.example.com/agents/demo"},
		{name: "over 2048 characters: rejected", docs: base + strings.Repeat("a", v1alpha1.AgentClassDocsMaxLength-len(base)+1)},
		{name: "space in the path: rejected", docs: "https://docs.example.com/agents/a demo"},
		{name: "trailing newline: rejected", docs: "https://docs.example.com/agents/demo\n"},
		{name: "terminal escape in the path: rejected", docs: "https://docs.example.com/\x1b[2J"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			class := &v1alpha1.AgentClass{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("docs-admission-%d", i), Namespace: "default"},
				Spec: v1alpha1.AgentClassSpec{
					SystemPrompt: v1alpha1.PromptSource{Inline: "you are an agent"},
					Docs:         tc.docs,
				},
			}
			err := env.Client.Create(ctx, class)
			goErr := v1alpha1.ValidateAgentClassDocs(tc.docs)

			if tc.accepted {
				assert.NoError(t, err, "the API server must accept this link")
				assert.NoError(t, goErr, "the read-side check must agree with admission")
				return
			}
			require.Error(t, err, "the API server must refuse this link")
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
			assert.Contains(t, err.Error(), "spec.docs")
			assert.Error(t, goErr, "the read-side check must agree with admission")
		})
	}
}
