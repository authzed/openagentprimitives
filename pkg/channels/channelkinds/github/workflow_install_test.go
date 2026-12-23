package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/credkind/githubapp"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/sensitive"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type installMinter struct{ t *testing.T }

type fixedEvents struct {
	events []string
	err    error
}

func (f fixedEvents) Events(context.Context, string, string, []byte) ([]string, error) {
	return f.events, f.err
}

func (m installMinter) Mint(_ context.Context, req githubapp.MintRequest) (githubapp.MintedToken, error) {
	require.Equal(m.t, "404", req.InstallationID)
	return githubapp.MintedToken{AccessToken: sensitive.NewSensitiveValue([]byte("install-token"))}, nil
}

func TestWorkflowInstallDiscoversAuthenticatedRepositoryPaths(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer install-token", r.Header.Get("Authorization"))
		require.Equal(t, "/repos/synthetic/widgets/actions/workflows", r.URL.Path)
		_, err := w.Write([]byte(`{"workflows":[{"id":101,"name":"Compile","path":".github/workflows/compile.yml","state":"active"},{"id":102,"name":"Retired","path":".github/workflows/retired.yml","state":"disabled_manually"}]}`))
		require.NoError(t, err)
	}))
	defer server.Close()
	wizard := &wizard{workflowMinter: installMinter{t}, workflowCatalog: httpWorkflowCatalog{baseURL: server.URL, client: server.Client()}, workflowEvents: fixedEvents{events: []string{"workflow_run"}}}
	in := channelkinds.WizardInput{Config: json.RawMessage(`{"trigger":{"event":"workflow_run","actions":["completed"],"readiness":"all_completed"}}`)}
	answers := map[string]string{keyInstallationID: "404", keyPrivateKeyPEM: "test-key", keyWorkflows: `{"synthetic/widgets":[".github/workflows/compile.yml"]}`}
	_, err := wizard.Resolve(context.Background(), in, answers)
	require.NoError(t, err)
	answers[keyWorkflows] = `{"synthetic/widgets":[".github/workflows/missing.yml"]}`
	_, err = wizard.Resolve(context.Background(), in, answers)
	require.ErrorContains(t, err, "Compile (.github/workflows/compile.yml)")
	answers[keyWorkflows] = `{"synthetic/widgets":[".github/workflows/retired.yml"]}`
	_, err = wizard.Resolve(context.Background(), in, answers)
	require.ErrorContains(t, err, "does not have active workflow")
}

// An App installation that is not subscribed to workflow_run would install
// cleanly and then never deliver anything, so install refuses it with the fix.
func TestWorkflowInstallRequiresWorkflowRunSubscription(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"workflows":[{"id":101,"name":"Compile","path":".github/workflows/compile.yml","state":"active"}]}`))
	}))
	defer catalog.Close()
	in := channelkinds.WizardInput{Config: json.RawMessage(`{"trigger":{"event":"workflow_run","actions":["completed"],"readiness":"all_completed"}}`)}
	for _, tc := range []struct {
		name    string
		events  fixedEvents
		wantErr []string
	}{
		{name: "subscribed to workflow_run: installs", events: fixedEvents{events: []string{"pull_request", "workflow_run"}}},
		{name: "subscribed only to pull_request: refused, names the fix", events: fixedEvents{events: []string{"pull_request"}},
			wantErr: []string{`not subscribed to the "Workflow run" event`, "subscribed: pull_request", "Subscribe to events"}},
		{name: "subscribed to nothing: refused", events: fixedEvents{}, wantErr: []string{"subscribed: none"}},
		{name: "subscriptions unreadable: refused, says what failed", events: fixedEvents{err: assert.AnError}, wantErr: []string{"check the App's event subscriptions"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wizard := &wizard{workflowMinter: installMinter{t}, workflowCatalog: httpWorkflowCatalog{baseURL: catalog.URL, client: catalog.Client()}, workflowEvents: tc.events}
			answers := map[string]string{keyInstallationID: "404", keyPrivateKeyPEM: "test-key", keyWorkflows: `{"synthetic/widgets":[".github/workflows/compile.yml"]}`}
			_, err := wizard.Resolve(context.Background(), in, answers)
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

// The subscription is read from the installation record, authenticated as the
// App with a JWT signed by its key.
func TestHTTPInstallationEventsReadsTheInstallationAsTheApp(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/app/installations/404", r.URL.Path)
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		assert.True(t, ok)
		assert.Equal(t, 2, strings.Count(bearer, "."), "the App authenticates with a JWT, not an installation token")
		_, _ = w.Write([]byte(`{"id":404,"events":["workflow_run","check_run"]}`))
	}))
	defer server.Close()
	events, err := httpInstallationEvents{baseURL: server.URL, client: server.Client()}.Events(context.Background(), "12", "404", keyPEM)
	require.NoError(t, err)
	assert.Equal(t, []string{"workflow_run", "check_run"}, events)
}
