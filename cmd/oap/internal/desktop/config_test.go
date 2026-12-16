package desktop_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/models"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/trustedkeys"
)

// providerCases enumerates every model provider the desktop setup form
// offers, with the provider-shaped facts the rest of the bring-up depends on:
// the env var the API key is passed as, the model registered as the cluster
// default when the form's model field is left blank, and the built-in catalog
// that default must appear in. TestModelProviderNames_CoversEveryProvider
// fails if a provider is added to desktop without a row here.
var providerCases = []struct {
	provider    string
	wantKeyVar  string
	wantDefault string
	catalog     map[string]models.ModelInfo
}{
	{provider: "anthropic", wantKeyVar: "ANTHROPIC_API_KEY", wantDefault: "claude-sonnet-5", catalog: models.Anthropic},
	{provider: "openai", wantKeyVar: "OPENAI_API_KEY", wantDefault: "gpt-5.5", catalog: models.OpenAI},
	{provider: "openrouter", wantKeyVar: "OPENROUTER_API_KEY", wantDefault: "openrouter/auto", catalog: models.OpenRouter},
}

// TestModelProviderNames_CoversEveryProvider ties the table above to the
// package's own list, so a fourth provider cannot be registered without the
// key-var / default-model / catalog assertions below being extended to it.
func TestModelProviderNames_CoversEveryProvider(t *testing.T) {
	want := []string{"chatgpt"} // Account auth has no key env or built-in default; covered separately below.
	for _, tc := range providerCases {
		want = append(want, tc.provider)
	}
	slices.Sort(want)
	assert.Equal(t, want, desktop.ModelProviderNames(), "every desktop model provider needs a row in providerCases")
}

func TestConfig_Validate_AcceptsEveryKnownProvider(t *testing.T) {
	// Personal-use default: just the provider + key. Built-in chat needs
	// nothing; channel, ngrok and the model name are optional.
	for _, tc := range providerCases {
		t.Run(tc.provider+": accepted with only a key", func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x"}}
			assert.NoError(t, c.Validate())
		})
	}
}

func TestConfig_Validate_Errors(t *testing.T) {
	cases := map[string]desktop.Config{
		"missing api key":          {Model: desktop.ModelConfig{Provider: "anthropic"}},
		"unknown model provider":   {Model: desktop.ModelConfig{Provider: "bogus", APIKey: "x"}},
		"empty model provider":     {Model: desktop.ModelConfig{APIKey: "x"}},
		"unknown external channel": {Model: desktop.ModelConfig{Provider: "anthropic", APIKey: "x"}, Channel: &desktop.ChannelConfig{Kind: "bogus"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) { assert.Error(t, c.Validate()) })
	}
}

// TestConfig_Validate_UnknownProviderNamesTheValidSet keeps the rejection
// actionable: it must say which value was wrong AND what would have worked,
// so a user who typed "claude" into config.json is not left guessing.
func TestConfig_Validate_UnknownProviderNamesTheValidSet(t *testing.T) {
	c := desktop.Config{Model: desktop.ModelConfig{Provider: "bogus", APIKey: "x"}}
	err := c.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"bogus"`)
	for _, name := range desktop.ModelProviderNames() {
		assert.Contains(t, err.Error(), name)
	}
}

// TestConfig_Validate_RejectsAModelFromAnotherProvider covers the hand-edit
// path: "Edit configuration…" reveals config.json in Finder, so switching
// model.provider while leaving the previous provider's model.name behind is a
// real way to end up with a cluster default the new provider cannot serve.
// Validate must catch it, and must NOT catch a model that is merely unknown —
// the built-in tables trail new releases, and OpenRouter's is sparse by
// design.
func TestConfig_Validate_RejectsAModelFromAnotherProvider(t *testing.T) {
	cases := []struct {
		name        string
		provider    string
		model       string
		wantErr     bool
		wantMention string
	}{
		{name: "anthropic model left behind under openai: rejected, names the real owner", provider: "openai", model: "claude-sonnet-5", wantErr: true, wantMention: "anthropic"},
		{name: "openai model left behind under anthropic: rejected", provider: "anthropic", model: "gpt-5.5", wantErr: true, wantMention: "openai"},
		{name: "openrouter's virtual model under anthropic: rejected", provider: "anthropic", model: "openrouter/auto", wantErr: true, wantMention: "openrouter"},
		{name: "namespaced openrouter id under anthropic: rejected", provider: "anthropic", model: "anthropic/claude-3.5-sonnet", wantErr: true, wantMention: "openrouter"},
		{name: "model the provider does serve: accepted", provider: "openai", model: "gpt-5.4-mini", wantErr: false},
		{name: "model no built-in table knows: accepted, tables trail releases", provider: "openai", model: "gpt-6-not-yet-tabled", wantErr: false},
		{name: "unlisted namespaced openrouter id: accepted", provider: "openrouter", model: "acme/some-new-model", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x", Name: tc.model}}
			err := c.Validate()
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantMention, "the rejection must name the provider that does serve the model")
			assert.Contains(t, err.Error(), tc.model)
		})
	}
}

// TestConfig_Validate_AcceptsEveryProvidersOwnDefault is the pairing of the
// two gates: the model Validate resolves for a blank name must itself survive
// Validate, or first-run setup would reject its own defaults.
func TestConfig_Validate_AcceptsEveryProvidersOwnDefault(t *testing.T) {
	for _, tc := range providerCases {
		t.Run(tc.provider+": its own default passes validation", func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x", Name: tc.wantDefault}}
			assert.NoError(t, c.Validate())
		})
	}
}

func TestConfig_EnvForInstall_EmitsTheSelectedProvidersKeyVar(t *testing.T) {
	for _, tc := range providerCases {
		t.Run(tc.provider+": only its own key var is set", func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x"}}
			env := c.EnvForInstall()
			assert.Equal(t, "sk-x", env[tc.wantKeyVar])
			for _, other := range providerCases {
				if other.wantKeyVar != tc.wantKeyVar {
					assert.NotContains(t, env, other.wantKeyVar, "another provider's key var must not be set")
				}
			}
			assert.NotContains(t, env, "NGROK_AUTHTOKEN", "no ngrok env unless a tunnel is configured")
		})
	}
}

func TestConfig_EffectiveModel_BlankNameFallsBackToTheProvidersDefault(t *testing.T) {
	for _, tc := range providerCases {
		t.Run(tc.provider+": blank name resolves to its default model", func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x"}}
			got, err := c.EffectiveModel()
			require.NoError(t, err)
			assert.Equal(t, tc.wantDefault, got)

			// Whitespace is not a model name: a form field holding only
			// spaces means the same thing as an empty one.
			c.Model.Name = "   "
			got, err = c.EffectiveModel()
			require.NoError(t, err)
			assert.Equal(t, tc.wantDefault, got)
		})
	}
}

// TestConfig_EffectiveModel_DefaultIsServedBySelectedProvider is the reason
// the default is per provider at all: registering a cluster default the
// selected provider cannot serve yields an install that looks configured and
// fails on its first turn. Each default must be an id in that provider's own
// built-in catalog. (models.OpenRouter is deliberately sparse — a missing
// entry there is not an error for pricing — so this asserts our default is
// one of the ids it does vouch for.)
func TestConfig_EffectiveModel_DefaultIsServedBySelectedProvider(t *testing.T) {
	for _, tc := range providerCases {
		t.Run(tc.provider+": default model is in its catalog", func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x"}}
			got, err := c.EffectiveModel()
			require.NoError(t, err)
			assert.Contains(t, tc.catalog, got, "%s is not a model the %s provider serves", got, tc.provider)
		})
	}
}

// TestConfig_EffectiveModel_ExplicitNameWins covers the setup form's optional
// model field, including OpenRouter's namespaced vendor/model ids — nothing
// in the resolution path may assume a bare name.
func TestConfig_EffectiveModel_ExplicitNameWins(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		model    string
		want     string
	}{
		{name: "anthropic: a bare id is used verbatim", provider: "anthropic", model: "claude-opus-4-8", want: "claude-opus-4-8"},
		{name: "openai: a bare id is used verbatim", provider: "openai", model: "gpt-5.4-mini", want: "gpt-5.4-mini"},
		{name: "openrouter: a namespaced id survives intact", provider: "openrouter", model: "anthropic/claude-3.5-sonnet", want: "anthropic/claude-3.5-sonnet"},
		{name: "openrouter: a namespaced id outside the built-in catalog is still accepted", provider: "openrouter", model: "acme/some-new-model", want: "acme/some-new-model"},
		{name: "anthropic: surrounding whitespace is trimmed", provider: "anthropic", model: "  claude-opus-4-8  ", want: "claude-opus-4-8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := desktop.Config{Model: desktop.ModelConfig{Provider: tc.provider, APIKey: "sk-x", Name: tc.model}}
			got, err := c.EffectiveModel()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestConfig_EffectiveModel_UnknownProviderFailsClosed proves the resolution
// fails loudly rather than handing the caller "" — a blank model name would
// be registered as the cluster default while every layer reported success.
func TestConfig_EffectiveModel_UnknownProviderFailsClosed(t *testing.T) {
	for name, c := range map[string]desktop.Config{
		"unknown provider":                        {Model: desktop.ModelConfig{Provider: "bogus", APIKey: "x"}},
		"empty provider":                          {Model: desktop.ModelConfig{APIKey: "x"}},
		"unknown provider with an explicit model": {Model: desktop.ModelConfig{Provider: "bogus", APIKey: "x", Name: "some-model"}},
	} {
		t.Run(name+": errors, resolves to no model", func(t *testing.T) {
			got, err := c.EffectiveModel()
			require.Error(t, err)
			assert.Empty(t, got)
			assert.Contains(t, err.Error(), "unknown model provider")
		})
	}
}

// TestConfig_SaveLoad_ModelNameSurvivesAndBlankStaysBlank covers the re-run
// path: an explicit model round-trips, and a config.json written before the
// field existed (no "name" key at all) still resolves — to the provider's
// default — rather than loading as an empty model.
func TestConfig_SaveLoad_ModelNameSurvivesAndBlankStaysBlank(t *testing.T) {
	dir := t.TempDir()
	in := desktop.Config{Model: desktop.ModelConfig{Provider: "openrouter", APIKey: "sk-x", Name: "anthropic/claude-3.5-sonnet"}}
	require.NoError(t, in.Save(dir))
	got, err := desktop.Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "anthropic/claude-3.5-sonnet", got.Model.Name)

	legacy := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacy), 0o700))
	require.NoError(t, os.WriteFile(legacy, []byte(`{"model":{"provider":"anthropic","apiKey":"sk-x"}}`), 0o600))
	old, err := desktop.Load(filepath.Dir(legacy))
	require.NoError(t, err)
	assert.Empty(t, old.Model.Name, "a config predating the field carries no model name")
	model, err := old.EffectiveModel()
	require.NoError(t, err)
	assert.Equal(t, "claude-sonnet-5", model, "a blank name resolves to the provider's default, not to nothing")
}

// TestConfig_SaveLoad_PersistsOnlyTheHash proves the on-disk round trip
// carries AdminPasswordHash (so a relaunch's desktop.Load sees it) and that
// the persisted JSON never contains a plaintext password field — there is
// no such field on Config to begin with, but this also guards against a
// future field rename accidentally reintroducing one under a different
// key.
func TestConfig_SaveLoad_PersistsOnlyTheHash(t *testing.T) {
	dir := t.TempDir()
	c := desktop.Config{
		Model:             desktop.ModelConfig{Provider: "anthropic", APIKey: "sk-x"},
		AdminPasswordHash: "$2a$12$abcdefghijklmnopqrstuv",
	}
	require.NoError(t, c.Save(dir))

	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "adminPasswordHash")
	assert.NotContains(t, string(raw), "password", "config.json must never carry a plaintext password field")

	got, err := desktop.Load(dir)
	require.NoError(t, err)
	assert.Equal(t, c.AdminPasswordHash, got.AdminPasswordHash)
}

func TestConfig_HealthNotificationsEnabled_DefaultsOnWhenNil(t *testing.T) {
	c := desktop.Config{Model: desktop.ModelConfig{Provider: "anthropic", APIKey: "sk-x"}}
	assert.True(t, c.HealthNotificationsEnabled(), "nil pointer means enabled by default")

	off := false
	c.HealthNotifications = &off
	assert.False(t, c.HealthNotificationsEnabled(), "explicit false disables")

	on := true
	c.HealthNotifications = &on
	assert.True(t, c.HealthNotificationsEnabled(), "explicit true enables")
}

func TestConfig_SaveLoad_PreservesHealthNotifications(t *testing.T) {
	dir := t.TempDir()
	off := false
	in := desktop.Config{
		Model:               desktop.ModelConfig{Provider: "anthropic", APIKey: "sk-x"},
		HealthNotifications: &off,
	}
	require.NoError(t, in.Save(dir))

	got, err := desktop.Load(dir)
	require.NoError(t, err)
	require.NotNil(t, got.HealthNotifications, "pointer must survive the round trip")
	assert.False(t, *got.HealthNotifications)
	assert.False(t, got.HealthNotificationsEnabled())
}

func TestEffectiveInstallSources(t *testing.T) {
	explicit := []desktop.InstallSource{{Prefix: "ghcr.io/acme/"}}
	empty := []desktop.InstallSource{}
	cases := []struct {
		name string
		in   *[]desktop.InstallSource
		want []desktop.InstallSource
	}{
		{name: "nil: the default allowlist", in: nil, want: desktop.DefaultInstallSources()},
		{name: "pointer to empty: disabled (no sources)", in: &empty, want: []desktop.InstallSource{}},
		{name: "explicit list: itself", in: &explicit, want: explicit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := desktop.Config{InstallSources: tc.in}.EffectiveInstallSources()
			assert.Equal(t, tc.want, got)
		})
	}
	assert.Equal(t, []desktop.InstallSource{{Prefix: trustedkeys.OAPAgentsPrefix}}, desktop.DefaultInstallSources())
}

func TestConfig_InstallSources_JSONRoundTrip(t *testing.T) {
	t.Run("absent stays nil", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, validConfig().Save(dir))
		got, err := desktop.Load(dir)
		require.NoError(t, err)
		assert.Nil(t, got.InstallSources)
	})
	t.Run("empty list stays non-nil empty", func(t *testing.T) {
		dir := t.TempDir()
		c := validConfig()
		c.InstallSources = &[]desktop.InstallSource{}
		require.NoError(t, c.Save(dir))
		raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"installSources": []`)
		got, err := desktop.Load(dir)
		require.NoError(t, err)
		require.NotNil(t, got.InstallSources)
		assert.Empty(t, *got.InstallSources)
	})
}

func TestAllowedSource(t *testing.T) {
	broad := desktop.InstallSource{Prefix: "ghcr.io/acme/"}
	narrow := desktop.InstallSource{Prefix: "ghcr.io/acme/agents/"}
	cases := []struct {
		name        string
		sources     []desktop.InstallSource
		ref         string
		want        desktop.InstallSource
		wantAllowed bool
		wantErr     bool
	}{
		{name: "default list allows a ref under the default prefix", sources: desktop.DefaultInstallSources(), ref: "ghcr.io/authzed/openagentprimitives/x:1", want: desktop.InstallSource{Prefix: trustedkeys.OAPAgentsPrefix}, wantAllowed: true},
		{name: "empty list: not allowed", sources: []desktop.InstallSource{}, ref: "ghcr.io/authzed/openagentprimitives/x:1"},
		{name: "overlapping entries: longest prefix returned", sources: []desktop.InstallSource{broad, narrow}, ref: "ghcr.io/acme/agents/x:1", want: narrow, wantAllowed: true},
		{name: "overlapping entries in reverse order: longest still returned", sources: []desktop.InstallSource{narrow, broad}, ref: "ghcr.io/acme/agents/x:1", want: narrow, wantAllowed: true},
		{name: "ref only under the broad entry: broad returned", sources: []desktop.InstallSource{broad, narrow}, ref: "ghcr.io/acme/other/x:1", want: broad, wantAllowed: true},
		{name: "non-matching ref: not allowed", sources: desktop.DefaultInstallSources(), ref: "ghcr.io/evil/x:1"},
		{name: "unparseable ref: error, not allowed", sources: desktop.DefaultInstallSources(), ref: "::bad", wantErr: true},
		{name: "invalid entry: error, not allowed", sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme"}}, ref: "ghcr.io/acme/x", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := desktop.AllowedSource(tc.sources, tc.ref)
			if tc.wantErr {
				require.Error(t, err)
				assert.False(t, ok, "an error must never come with allowed=true")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantAllowed, ok)
			if tc.wantAllowed {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestConfig_ValidateInstallSources(t *testing.T) {
	cases := []struct {
		name    string
		sources []desktop.InstallSource
		wantErr string
	}{
		{name: "valid entries: ok", sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/"}, {Prefix: "ghcr.io/acme/agents/"}}},
		{name: "empty list: ok (links disabled)", sources: []desktop.InstallSource{}},
		{name: "scheme in prefix: rejected", sources: []desktop.InstallSource{{Prefix: "https://x/"}}, wantErr: "install source"},
		{name: "duplicate prefixes: rejected", sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/"}, {Prefix: "ghcr.io/acme/"}}, wantErr: "duplicate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			c.InstallSources = &tc.sources
			assert.NoError(t, c.Validate(), "install sources never fail the whole config")
			err := c.ValidateInstallSources()
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// A malformed install source must not make the whole config invalid (that
// would send a running install back to first-run setup), and must never be
// read as "use the default allowlist": links are refused instead, at the
// point they are used.
func TestConfig_MalformedInstallSource(t *testing.T) {
	base := desktop.Config{Model: desktop.ModelConfig{Provider: "anthropic", APIKey: "sk-x"}}
	cases := []struct {
		name    string
		sources []desktop.InstallSource
		wantErr string
	}{
		{name: "missing trailing slash: config valid, entry refused by name", sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/agents"}}, wantErr: `"ghcr.io/acme/agents"`},
		{name: "duplicate entry: config valid, entry refused by name", sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/"}, {Prefix: "ghcr.io/acme/"}}, wantErr: `duplicate install source "ghcr.io/acme/"`},
		{name: "well-formed list: config valid, entries valid", sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.InstallSources = &tc.sources
			assert.NoError(t, c.Validate(), "an install-source problem never invalidates the rest of the config")
			err := c.ValidateInstallSources()
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			}
			assert.Equal(t, tc.sources, c.EffectiveInstallSources(), "the stored list is used as stored, never swapped for the default")
		})
	}
}

func TestConfigChatGPTRequiresAccountAndModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model desktop.ModelConfig
		valid bool
	}{
		{"account and available model", desktop.ModelConfig{Provider: "chatgpt", Account: "oaiapp_test", Name: "gpt-5.5"}, true},
		{"missing account", desktop.ModelConfig{Provider: "chatgpt", Name: "gpt-5.5"}, false},
		{"missing model", desktop.ModelConfig{Provider: "chatgpt", Account: "oaiapp_test"}, false},
		{"API key is not subscription login", desktop.ModelConfig{Provider: "chatgpt", Account: "oaiapp_test", Name: "gpt-5.5", APIKey: "sk-key"}, false},
		{"API-key provider with account is rejected", desktop.ModelConfig{Provider: "openai", APIKey: "sk-key", Account: "oaiapp_test"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := desktop.Config{Model: tc.model}
			if tc.valid {
				require.NoError(t, c.Validate())
				assert.Empty(t, c.EnvForInstall())
			} else {
				assert.Error(t, c.Validate())
			}
		})
	}
}

func TestConfig_TokenSecretName(t *testing.T) {
	cases := []struct {
		name  string
		model desktop.ModelConfig
		want  string
	}{
		{name: "API-key provider: the shared default Secret", model: desktop.ModelConfig{Provider: "openai", APIKey: "sk"}, want: "model-default-token"},
		{name: "API-key provider with a stray account: still the shared default, never an account Secret", model: desktop.ModelConfig{Provider: "openai", APIKey: "sk", Account: "oaiapp_x"}, want: "model-default-token"},
		{name: "account provider: that account's Secret", model: desktop.ModelConfig{Provider: "chatgpt", Account: "oaiapp_x"}, want: desktop.AccountTokenSecretName("oaiapp_x")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, desktop.Config{Model: tc.model}.TokenSecretName())
		})
	}
}
