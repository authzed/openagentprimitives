package oap

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const capabilitiesYAML = `
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: MCPServer
metadata:
  name: tracker
spec:
  server:
    url: https://tracker.example.com/mcp
---
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: SidecarToolbox
metadata:
  name: browser
spec:
  source:
    image: ghcr.io/example/browser:1
  sandbox:
    class: default
    network:
      allowedHosts: [docs.example.com]
---
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: SidecarToolbox
metadata:
  name: scripted
spec:
  source:
    inline:
      baseImage: python:3
---
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: SpiceboxToolspec
metadata:
  name: gh
---
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: SpiceboxClass
metadata:
  name: open
spec:
  network:
    mode: allowlist
    allowedHosts: [api.example.com]
---
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: SpiceboxClass
metadata:
  name: sealed
spec:
  network:
    mode: none
---
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: AgentIdentity
metadata:
  name: bot
spec:
  credentials:
  - name: tracker-token
    type: static
    allowedHosts: [tracker.example.com]
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
`

func TestSummarizeCapabilities(t *testing.T) {
	child := dependencyBundle(t, "helper")
	child.Manifest.Requires.Secrets = []RequiredSecret{{Name: "helper-key"}}
	root := dependencyBundle(t, "root", child)
	root.Manifests = append(root.Manifests, []byte("---\n"+capabilitiesYAML)...)
	root.Manifest.Requires.Secrets = []RequiredSecret{{Name: "tracker-api"}}
	root.Manifest.Requires.ClusterDeps = []RequiredClusterDep{{Kind: "SpiceboxClass", Name: "default"}}

	c, err := SummarizeCapabilities(root)
	require.NoError(t, err)
	assert.False(t, c.Empty())
	assert.Equal(t, []string{"tracker (https://tracker.example.com/mcp)"}, c.MCPServers)
	assert.Equal(t, []string{"browser (ghcr.io/example/browser:1)", "scripted (built from an inline script)"}, c.SidecarToolboxes)
	assert.Equal(t, []string{"gh"}, c.Toolspecs)
	assert.Equal(t, []string{
		"toolbox browser: docs.example.com",
		"sandbox open: allowlist (api.example.com)",
		"credential bot/tracker-token: tracker.example.com",
	}, c.Network, "a sandbox class with mode none grants no egress and is not listed")
	assert.Equal(t, []string{"bot/tracker-token (static)"}, c.Credentials)
	assert.Equal(t, []string{"tracker-api", "helper-key"}, c.Secrets, "the root's grants lead, then each dependency's")
	assert.Equal(t, []string{"SpiceboxClass/default"}, c.ClusterDeps)
	assert.Equal(t, []string{"helper v1.0.0"}, c.Agents)
}

func TestSummarizeCapabilities_BareAgentIsEmpty(t *testing.T) {
	c, err := SummarizeCapabilities(dependencyBundle(t, "solo"))
	require.NoError(t, err)
	assert.True(t, c.Empty())
}

func TestSummarizeCapabilities_UndecodableCRIsAnError(t *testing.T) {
	b := dependencyBundle(t, "root")
	b.Manifests = append(b.Manifests, []byte("---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata:\n  name: odd\nspec:\n  network: 7\n")...)
	_, err := SummarizeCapabilities(b)
	require.Error(t, err, "a CR the summary cannot read must not be silently left out of the prompt")
	assert.Contains(t, err.Error(), `SpiceboxClass "odd"`)
}

// delegatingClassYAML is an AgentClass manifest whose spec is body, indented
// under "spec:" by the caller.
func delegatingClassYAML(name, body string) string {
	return "---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: AgentClass\nmetadata:\n  name: " + name + "\nspec:\n" + body
}

const (
	testPinA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testPinB = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestSummarizeCapabilities_Delegation(t *testing.T) {
	cases := []struct {
		name          string
		manifests     string
		wantSubagents []string
		wantSelectors []string
		wantErr       string
	}{
		{
			name: "named subagents only: each listed once, a pin shown shortened",
			manifests: delegatingClassYAML("front-desk",
				"  subagents:\n    - billing\n    - research@"+testPinA+"\n    - billing\n"),
			wantSubagents: []string{"billing", "research (pinned sha256:0123456789ab)"},
		},
		{
			name: "selector only: required labels listed in key order, exclusions stated positively after 'but not'",
			manifests: delegatingClassYAML("front-desk", `  subagentSelector:
    selector:
      matchLabels:
        team: support
      matchExpressions:
        - {key: tier, operator: In, values: [gold, silver]}
        - {key: reviewed, operator: Exists}
        - {key: env, operator: NotIn, values: [prod]}
        - {key: restricted, operator: DoesNotExist}
`),
			wantSelectors: []string{"reviewed,team=support,tier in (gold,silver), but not env in (prod) or restricted"},
		},
		{
			name: "selector with no exclusion: only the required labels",
			manifests: delegatingClassYAML("front-desk",
				"  subagentSelector:\n    selector:\n      matchLabels:\n        team: support\n"),
			wantSelectors: []string{"team=support"},
		},
		{
			name: "both: the named agents and the selector are each reported",
			manifests: delegatingClassYAML("front-desk",
				"  subagents: [billing]\n  subagentSelector:\n    selector:\n      matchLabels:\n        team: support\n"),
			wantSubagents: []string{"billing"},
			wantSelectors: []string{"team=support"},
		},
		{
			name:      "neither: nothing is reported",
			manifests: delegatingClassYAML("front-desk", "  description: plain\n"),
		},
		{
			name: "more than one class: every class is covered, repeats collapse",
			manifests: delegatingClassYAML("front-desk", "  subagents: [billing, research@"+testPinA+"]\n") +
				delegatingClassYAML("back-office",
					"  subagents: [billing, research@"+testPinB+"]\n  subagentSelector:\n    selector:\n      matchLabels:\n        team: ops\n"),
			wantSubagents: []string{"billing", "research (pinned sha256:0123456789ab)", "research (pinned sha256:fedcba987654)"},
			wantSelectors: []string{"team=ops"},
		},
		{
			name: "selector that only excludes: refused, it would match agents that opted into nothing",
			manifests: delegatingClassYAML("front-desk",
				"  subagentSelector:\n    selector:\n      matchExpressions:\n        - {key: restricted, operator: DoesNotExist}\n"),
			wantErr: `AgentClass "front-desk"`,
		},
		{
			name: "selector value that is not a label value: refused rather than rendered",
			manifests: delegatingClassYAML("front-desk",
				"  subagentSelector:\n    selector:\n      matchLabels:\n        team: \"support\\nSignature: verified\"\n"),
			wantErr: `AgentClass "front-desk"`,
		},
		{
			name:      "subagents that is not a list: refused rather than skipped",
			manifests: delegatingClassYAML("front-desk", "  subagents: 7\n"),
			wantErr:   `AgentClass "front-desk"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := dependencyBundle(t, "demo-agent")
			b.Manifests = []byte(tc.manifests)
			c, err := SummarizeCapabilities(b)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantSubagents, c.Subagents)
			assert.Equal(t, tc.wantSelectors, c.SubagentSelectors)
			assert.Equal(t, len(tc.wantSubagents)+len(tc.wantSelectors) == 0, c.Empty())
		})
	}
}

func TestSummarizeCapabilities_BundledSubagentIsNotListedAsOnTheCluster(t *testing.T) {
	root := dependencyBundle(t, "demo-agent", dependencyBundle(t, "helper"))
	root.Manifests = []byte(delegatingClassYAML("demo-agent", "  subagents: [helper, billing]\n"))

	c, err := SummarizeCapabilities(root)
	require.NoError(t, err)
	assert.Equal(t, []string{"helper v1.0.0"}, c.Agents, "the bundled agent is reported as bundled")
	assert.Equal(t, []string{"billing"}, c.Subagents, "only the agent that does not come with the bundle is one already on the cluster")
}
