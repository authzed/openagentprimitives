package validator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/spec"
)

// TestCodecovbotGhRO runs the codecovbot example's read-only gh spec, through
// its testdata copy, against the endpoints the agent uses and the ways out of
// them: another method, a body, another host, traversal, another repository.
func TestCodecovbotGhRO(t *testing.T) {
	tk := loadGhToolkit(t)
	sp, err := spec.Load("testdata/codecovbot-gh-ro.yaml")
	require.NoError(t, err)
	for _, tt := range []struct {
		name  string
		argv  []string
		allow bool
	}{
		{"repository metadata: allowed", []string{"api", "repos/acme/widget"}, true},
		{"pull request: allowed", []string{"api", "repos/acme/widget/pulls/7"}, true},
		{"pull request commits: allowed", []string{"api", "repos/acme/widget/pulls/7/commits"}, true},
		{"run artifacts: allowed", []string{"api", "repos/acme/widget/actions/runs/123/artifacts"}, true},
		{"run attempt: allowed", []string{"api", "repos/acme/widget/actions/runs/123/attempts/2"}, true},
		{"workflow runs: allowed", []string{"api", "repos/acme/widget/actions/workflows/coverage.yml/runs"}, true},
		{"runs with a query: allowed", []string{"api", "repos/acme/widget/actions/runs?per_page=100&head_sha=abc"}, true},
		{"traversal out of actions: denied", []string{"api", "repos/acme/widget/actions/runs/1/../../issues"}, false},
		{"pull request comments: denied", []string{"api", "repos/acme/widget/pulls/7/comments"}, false},
		{"issues: denied", []string{"api", "repos/acme/widget/issues/1/comments"}, false},
		{"query containing a slash: denied", []string{"api", "repos/acme/widget/actions/runs?x=a/b"}, false},
		{"POST method: denied", []string{"api", "repos/acme/widget/pulls/7", "--method", "POST"}, false},
		{"implicit POST through a body field: denied", []string{"api", "repos/acme/widget/pulls/7", "--raw-field", "x=y"}, false},
		{"host override: denied", []string{"api", "repos/acme/widget/pulls/7", "--hostname", "evil.test"}, false},
		{"repository not configured: denied", []string{"api", "repos/acme/other/pulls/7"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dec, err := Check(tk, sp, Invocation{Argv: tt.argv, Config: map[string]any{"allowedRepos": []any{"acme/widget"}}})
			require.NoError(t, err)
			assert.Equal(t, tt.allow, dec.Allow, "%v: %+v", tt.argv, dec.FailedOn)
		})
	}
}
