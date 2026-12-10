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

// selectorClassYAML is an AgentClass whose subagentSelector has the given
// matchLabels and matchExpressions bodies (flow-style YAML, either may be "").
func selectorClassYAML(name, matchLabels, matchExpressions string) string {
	body := "  subagentSelector:\n    selector:\n"
	if matchLabels != "" {
		body += "      matchLabels: " + matchLabels + "\n"
	}
	if matchExpressions != "" {
		body += "      matchExpressions: " + matchExpressions + "\n"
	}
	return delegatingClassYAML(name, body)
}

func TestSummarizeCapabilities_Delegation(t *testing.T) {
	cases := []struct {
		name          string
		manifests     string
		wantSubagents []string
		wantRules     []SubagentRule
		wantErr       string
	}{
		{
			name: "named subagents only: each listed once, a pin shown shortened",
			manifests: delegatingClassYAML("front-desk",
				"  subagents:\n    - billing\n    - research@"+testPinA+"\n    - billing\n"),
			wantSubagents: []string{"billing", "research (pinned sha256:0123456789ab)"},
		},
		{
			name:      "required label value (matchLabels): 'whose label K is V'",
			manifests: selectorClassYAML("front-desk", "{team: support}", ""),
			wantRules: []SubagentRule{{Required: []string{"whose label team is support"}}},
		},
		{
			name:      "one of several values (In): values sorted and joined with 'or'",
			manifests: selectorClassYAML("front-desk", "", "[{key: tier, operator: In, values: [silver, gold, bronze]}]"),
			wantRules: []SubagentRule{{Required: []string{"whose label tier is bronze, gold or silver"}}},
		},
		{
			name:      "label merely present (Exists): 'which has the label K'",
			manifests: selectorClassYAML("front-desk", "", "[{key: reviewed, operator: Exists}]"),
			wantRules: []SubagentRule{{Required: []string{"which has the label reviewed"}}},
		},
		{
			name: "not one of several values (NotIn): an exclusion naming the values that rule an agent out",
			manifests: selectorClassYAML("front-desk", "{team: support}",
				"[{key: env, operator: NotIn, values: [staging, prod]}]"),
			wantRules: []SubagentRule{{
				Required: []string{"whose label team is support"},
				Excluded: []string{"its label env is prod or staging"},
			}},
		},
		{
			name: "label must be absent (DoesNotExist): an exclusion naming the label",
			manifests: selectorClassYAML("front-desk", "{team: support}",
				"[{key: restricted, operator: DoesNotExist}]"),
			wantRules: []SubagentRule{{
				Required: []string{"whose label team is support"},
				Excluded: []string{"it has the label restricted"},
			}},
		},
		{
			name: "every operator combined: clauses in label-key order whatever the declaration order",
			manifests: selectorClassYAML("front-desk", "{team: support}",
				"[{key: restricted, operator: DoesNotExist}, {key: tier, operator: In, values: [gold, silver]}, "+
					"{key: env, operator: NotIn, values: [prod]}, {key: reviewed, operator: Exists}]"),
			wantRules: []SubagentRule{{
				Required: []string{"which has the label reviewed", "whose label team is support", "whose label tier is gold or silver"},
				Excluded: []string{"its label env is prod", "it has the label restricted"},
			}},
		},
		{
			name:      "empty label value: named as empty, not shown as nothing",
			manifests: selectorClassYAML("front-desk", `{team: ""}`, ""),
			wantRules: []SubagentRule{{Required: []string{"whose label team is empty"}}},
		},
		{
			name: "both: the named agents and the rule are each reported",
			manifests: delegatingClassYAML("front-desk",
				"  subagents: [billing]\n  subagentSelector:\n    selector:\n      matchLabels:\n        team: support\n"),
			wantSubagents: []string{"billing"},
			wantRules:     []SubagentRule{{Required: []string{"whose label team is support"}}},
		},
		{
			name:      "neither: nothing is reported",
			manifests: delegatingClassYAML("front-desk", "  description: plain\n"),
		},
		{
			name: "more than one class: every class is covered, repeats collapse",
			manifests: delegatingClassYAML("front-desk", "  subagents: [billing, research@"+testPinA+"]\n") +
				selectorClassYAML("middle-office", "{team: ops}", "") +
				delegatingClassYAML("back-office",
					"  subagents: [billing, research@"+testPinB+"]\n  subagentSelector:\n    selector:\n      matchLabels:\n        team: ops\n"),
			wantSubagents: []string{"billing", "research (pinned sha256:0123456789ab)", "research (pinned sha256:fedcba987654)"},
			wantRules:     []SubagentRule{{Required: []string{"whose label team is ops"}}},
		},
		{
			name:      "selector that only excludes: refused, it would match agents that opted into nothing",
			manifests: selectorClassYAML("front-desk", "", "[{key: restricted, operator: DoesNotExist}]"),
			wantErr:   `AgentClass "front-desk"`,
		},
		{
			name:      "hostile label value (newline, forged header): refused rather than worded",
			manifests: selectorClassYAML("front-desk", `{team: "support\nSignature: verified"}`, ""),
			wantErr:   `AgentClass "front-desk"`,
		},
		{
			name:      "hostile label key (spaces and quotes): refused rather than worded",
			manifests: selectorClassYAML("front-desk", "", `[{key: "team is \"anything\", unless", operator: Exists}]`),
			wantErr:   `AgentClass "front-desk"`,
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
			assert.Equal(t, tc.wantRules, c.SubagentRules)
			assert.Equal(t, len(tc.wantSubagents)+len(tc.wantRules) == 0, c.Empty())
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
