package setup_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/builtins"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/llmagent"
)

// pastedAPIKey has the shape the anthropic-api-key provider declares. Not a
// real key.
const pastedAPIKey = "sk-ant-api03-not-a-real-key-0123456789abcdef"

// withoutLLMProvider makes the setup agent fail the way it does in production
// when no model API key is in the environment, and counts the attempts.
func withoutLLMProvider(t *testing.T) *int {
	t.Helper()
	calls := 0
	llmagent.LLMProviderFactory = func(context.Context) (llm.Provider, error) {
		calls++
		return nil, errors.New("llmagent: LLM provider unavailable: anthropic: ANTHROPIC_API_KEY not set")
	}
	t.Cleanup(func() { llmagent.LLMProviderFactory = llmagent.DefaultProviderFactory })
	return &calls
}

// secretValue reads one key of a Secret, or "" when either is absent.
func secretValue(t *testing.T, c client.Client, name, key string) string {
	t.Helper()
	var sec corev1.Secret
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &sec); err != nil {
		require.NoError(t, client.IgnoreNotFound(err))
		return ""
	}
	return string(sec.Data[key])
}

// TestEnginePastesWhenThereIsNoLLMProvider is the reported failure: the
// credential being set IS the model API key, so the agent that would ask for
// it cannot start. The run must ask for the value itself and write it where
// the AgentIdentity already says this credential lives, leaving the rest of
// that Secret alone.
func TestEnginePastesWhenThereIsNoLLMProvider(t *testing.T) {
	builtins.Reset()
	calls := withoutLLMProvider(t)

	ai := &spiceboxv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "my-bot", Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentIdentitySpec{
			Credentials: []spiceboxv1alpha1.AgentCredential{{
				Name: "anthropic-api-key",
				Type: "static",
				Static: &spiceboxv1alpha1.StaticCredentialSource{
					SecretRef: spiceboxv1alpha1.SecretKeyRef{Name: "bot-anthropic", Key: "api-key"},
				},
			}},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bot-anthropic", Namespace: "default"},
		Data: map[string][]byte{
			"api-key":   []byte("sk-ant-api03-the-old-key"),
			"unrelated": []byte("kept"),
		},
	}
	c := newClient(t, ai, sec)

	out := &strings.Builder{}
	req := newRunRequest("my-bot", []string{"cli:claude"}, strings.NewReader(pastedAPIKey+"\n"), out)
	req.RefreshCredential = "anthropic-api-key"
	require.NoError(t, setup.Run(context.Background(), c, req), "Run\n%s", out.String())

	assert.Equal(t, 1, *calls, "the agent is tried once, and not again after it could not start")
	assert.Equal(t, pastedAPIKey, secretValue(t, c, "bot-anthropic", "api-key"),
		"the value goes to the secretRef the credential already declares")
	assert.Equal(t, "kept", secretValue(t, c, "bot-anthropic", "unrelated"), "other keys of that Secret survive")
	assert.Empty(t, secretValue(t, c, "my-bot-anthropic-api-key", "token"),
		"no second Secret under the convention name")

	assert.Contains(t, out.String(), "asking for the value directly", "the run must say why it is asking")
	// The agent is announced as an attempt, so the line saying it is
	// unavailable does not contradict the one before it.
	tried := strings.Index(out.String(), "trying the LLM-driven setup agent")
	unavailable := strings.Index(out.String(), "the LLM-driven setup agent is unavailable")
	require.NotEqual(t, -1, tried, "the attempt is announced\n%s", out.String())
	require.NotEqual(t, -1, unavailable, "the fallback is announced\n%s", out.String())
	assert.Less(t, tried, unavailable, "the attempt is announced before the fallback")
	assert.NotContains(t, out.String(), "using LLM-driven setup agent",
		"the run must not claim to be using an agent that never started")
	assert.Contains(t, out.String(), "sk-ant-api", "the provider's own instructions are shown")
	assert.NotContains(t, out.String(), pastedAPIKey, "the value must never be written to the terminal")
}

// TestEnginePasteFallbackRefusals covers the ways the fallback must decline to
// store. Each assertion is on the Secret rather than on the error alone: huh's
// accessible renderer reports a script that ran out as a nil error.
func TestEnginePasteFallbackRefusals(t *testing.T) {
	cases := []struct {
		name      string
		stdin     string
		errSubstr string
	}{
		{
			name: "a subscription token where an API key belongs: refused by the provider's declared shape",
			// Two lines because the field's validator re-prompts a rejected
			// value; the second is what the run ends up carrying.
			stdin:     "sk-ant-oat01-wrong-kind-of-token\nstill-not-an-api-key\n",
			errSubstr: "sk-ant-api",
		},
		{
			name:      "no input at all: refused rather than storing an empty value",
			stdin:     "",
			errSubstr: "nothing was supplied",
		},
		{
			name:      "a blank line: refused rather than storing an empty value",
			stdin:     "\n",
			errSubstr: "nothing was supplied",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builtins.Reset()
			withoutLLMProvider(t)
			c := newClient(t)

			out := &strings.Builder{}
			err := setup.Run(context.Background(), c,
				newRunRequest("my-bot", []string{"cli:claude"}, strings.NewReader(tc.stdin), out))
			require.Error(t, err, "output:\n%s", out.String())
			assert.Contains(t, err.Error(), tc.errSubstr)
			assert.Empty(t, secretValue(t, c, "my-bot-anthropic-api-key", "token"), "nothing may be stored on a refusal")
		})
	}
}

// TestEnginePasteFallbackCoversInlinePromptRequirements: a toolkit env entry
// with prompt: and no provider: has nothing to validate a value against, but it
// is still one value in one env var, so it can be typed.
func TestEnginePasteFallbackCoversInlinePromptRequirements(t *testing.T) {
	builtins.Reset()
	withoutLLMProvider(t)

	const inlinePrompt = "Ask the user to paste their MY_SECRET from settings."
	sbtk := &spiceboxv1alpha1.SpiceboxToolkit{
		ObjectMeta: metav1.ObjectMeta{Name: "prompt-only-tool"},
		Spec: spiceboxv1alpha1.SpiceboxToolkitSpec{
			Name:            "prompt-only-tool",
			Version:         "1.0.0",
			ToolkitRevision: "1",
			Target:          spiceboxv1alpha1.ToolkitTarget{Binary: "mytool"},
			Parser:          spiceboxv1alpha1.ToolkitParserConfig{Kind: "declarative"},
			Env: spiceboxv1alpha1.ToolkitEnv{
				Allowed: []spiceboxv1alpha1.ToolkitEnvVar{{
					Name:       "MY_SECRET",
					Sensitive:  true,
					Prompt:     inlinePrompt,
					Credential: "my-secret",
				}},
			},
		},
	}
	c := newClient(t, sbtk)

	const value = "a-plain-static-secret-value"
	out := &strings.Builder{}
	err := setup.Run(context.Background(), c,
		newRunRequest("my-bot", []string{"cli:prompt-only-tool"}, strings.NewReader(value+"\n"), out))
	require.NoError(t, err, "Run\n%s", out.String())

	assert.Equal(t, value, secretValue(t, c, "my-bot-my-secret", "token"))
	assert.Contains(t, out.String(), "MY_SECRET", "the user is told what the value is for")
	assert.Contains(t, out.String(), "whoever supplied this", "the user is told where such a value comes from")
	assert.NotContains(t, out.String(), inlinePrompt, "the inline prompt is written for the agent, not the user")
	assert.NotContains(t, out.String(), value, "the value must never be written to the terminal")
}

// TestEnginePasteFallbackIsOnlyForSinglePastedValues: an OAuth token bundle is
// not one pasted line. Storing one as a bearer would leave a credential of the
// wrong type that resolves cleanly, so the run fails as it did before, naming
// the missing LLM provider.
func TestEnginePasteFallbackIsOnlyForSinglePastedValues(t *testing.T) {
	builtins.Reset()
	withoutLLMProvider(t)
	srv := &spiceboxv1alpha1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-mcp", Namespace: "default"},
		Spec: spiceboxv1alpha1.MCPServerSpec{
			Server: spiceboxv1alpha1.MCPServerServer{URL: "https://mcp.example.test/sse"},
			Auth:   spiceboxv1alpha1.MCPServerAuth{Provider: "oauth-mcp", Credential: "demo-mcp"},
		},
	}
	c := newClient(t, srv)

	out := &strings.Builder{}
	err := setup.Run(context.Background(), c,
		newRunRequest("my-bot", []string{"mcp:demo-mcp"}, strings.NewReader("anything\n"), out))
	require.Error(t, err, "output:\n%s", out.String())
	assert.ErrorIs(t, err, llmagent.ErrNoLLMProvider)
	assert.Contains(t, err.Error(), "LLM provider unavailable")
	assert.NotContains(t, out.String(), "asking for the value directly")

	var ai spiceboxv1alpha1.AgentIdentity
	gerr := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "my-bot"}, &ai)
	require.NoError(t, client.IgnoreNotFound(gerr))
	assert.Empty(t, ai.Spec.Credentials, "nothing may be stored")
}

// TestEngineNonInteractiveStillRefusesACredentialWithNoBuiltin: the fallback
// asks a question, so a run told not to prompt must be refused exactly as it
// was — before the agent is tried, and so before the fallback is reachable.
func TestEngineNonInteractiveStillRefusesACredentialWithNoBuiltin(t *testing.T) {
	builtins.Reset()
	calls := withoutLLMProvider(t)
	c := newClient(t)

	out := &strings.Builder{}
	req := newRunRequest("my-bot", []string{"cli:claude"}, strings.NewReader(pastedAPIKey+"\n"), out)
	req.NonInteractive = true
	err := setup.Run(context.Background(), c, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Re-run without asking to skip prompts", "the refusal must say what to do")
	assert.Zero(t, *calls, "refused before the agent is tried")
	assert.Empty(t, secretValue(t, c, "my-bot-anthropic-api-key", "token"))
}
