package github

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github/appprovision"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/wizardkeys"
)

type fixedAppConfig struct {
	url   string
	err   error
	reads *int
}

func (f fixedAppConfig) ReadAppConfig(context.Context, appprovision.ReadAppConfigParams) (*appprovision.AppConfig, error) {
	if f.reads != nil {
		*f.reads++
	}
	if f.err != nil {
		return nil, f.err
	}
	return &appprovision.AppConfig{WebhookURL: f.url}, nil
}

// An App has one webhook URL, and the route picks the Channel from its path,
// so install refuses to point a second Channel at an App whose webhook already
// names a different one, and says to use a separate App.
func TestWizardRefusesAnAppAlreadyServingAnotherChannel(t *testing.T) {
	in := channelkinds.WizardInput{Namespace: "team"}
	for _, tc := range []struct {
		name    string
		source  string
		cfg     fixedAppConfig
		wantErr []string
		noReads bool
	}{
		{name: "webhook names another Channel: refused, says to use a separate App",
			source: appSourceExisting, cfg: fixedAppConfig{url: "https://oap.example.test/webhooks/github/team/pr-review"},
			wantErr: []string{"already delivers its webhooks to Channel team/pr-review", "register a separate GitHub App for Channel team/ci-review",
				"If Channel team/pr-review no longer exists", channelevents.WebhookPathFor("github", "team", "ci-review")}},
		{name: "webhook names another Channel behind a path prefix: refused",
			source: appSourceExisting, cfg: fixedAppConfig{url: "https://oap.example.test/oap/webhooks/github/other/pr-review"},
			wantErr: []string{"Channel other/pr-review"}},
		{name: "webhook names this same Channel: a re-install, allowed",
			source: appSourceExisting, cfg: fixedAppConfig{url: "https://oap.example.test/webhooks/github/team/ci-review"}},
		{name: "webhook is not a Channel route: left to the drift check, allowed",
			source: appSourceExisting, cfg: fixedAppConfig{url: "https://elsewhere.example.test/hooks"}},
		{name: "no webhook URL: allowed", source: appSourceExisting},
		{name: "App configuration unreadable: refused, says what it was checking",
			source: appSourceExisting, cfg: fixedAppConfig{err: assert.AnError}, wantErr: []string{"not already serving another Channel"}},
		{name: "App registered by this run: not read at all", source: "", noReads: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			tc.cfg.reads = &reads
			w := &wizard{appConfig: tc.cfg}
			answers := map[string]string{keyAppSource: tc.source, keyAppID: "12", keyPrivateKeyPEM: "test-key", wizardkeys.KeyChannelName: "ci-review"}
			_, err := w.Resolve(context.Background(), in, answers)
			if tc.noReads {
				assert.Zero(t, reads)
			}
			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tc.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}
