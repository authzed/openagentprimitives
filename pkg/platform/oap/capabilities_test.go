package oap

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

	c, err := summarizeBundle(t, root)
	require.NoError(t, err)
	assert.False(t, c.Empty())
	assert.Equal(t, []string{"tracker (https://tracker.example.com/mcp)"}, c.MCPServers)
	assert.Equal(t, []string{"browser (ghcr.io/example/browser:1)", "scripted (built from an inline script)"}, c.SidecarToolboxes)
	assert.Equal(t, []string{"gh"}, c.Toolspecs)
	assert.Equal(t, []string{
		"toolbox browser: docs.example.com (recorded, not enforced per host)",
		"sandbox open: allowlist (api.example.com, recorded, not enforced per host)",
		"credential bot/tracker-token: tracker.example.com",
	}, c.Network, "a sandbox class with mode none grants no egress and is not listed")
	assert.Equal(t, []string{"bot/tracker-token (static)"}, c.Credentials)
	assert.Equal(t, []string{"tracker-api", "helper-key"}, c.Secrets, "the root's grants lead, then each dependency's")
	assert.Equal(t, []string{"SpiceboxClass/default"}, c.ClusterDeps)
	assert.Equal(t, []string{"helper v1.0.0"}, c.Agents)
}

func TestSummarizeCapabilities_BareAgentIsEmpty(t *testing.T) {
	c, err := summarizeBundle(t, dependencyBundle(t, "solo"))
	require.NoError(t, err)
	assert.True(t, c.Empty())
}

func TestSummarizeCapabilities_UndecodableCRIsAnError(t *testing.T) {
	b := dependencyBundle(t, "root")
	b.Manifests = append(b.Manifests, []byte("---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata:\n  name: odd\nspec:\n  network: 7\n")...)
	_, err := summarizeBundle(t, b)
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
			c, err := summarizeBundle(t, b)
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

	c, err := summarizeBundle(t, root)
	require.NoError(t, err)
	assert.Equal(t, []string{"helper v1.0.0"}, c.Agents, "the bundled agent is reported as bundled")
	assert.Equal(t, []string{"billing"}, c.Subagents, "only the agent that does not come with the bundle is one already on the cluster")
}

// summarizeBundle summarizes root's CRs exactly as shipped, with each
// embedded agent known by its own name. Install summarizes its own planned
// CRs instead (install.GraphPlan.SummaryNodes); this is only for exercising
// the summary itself.
func summarizeBundle(t *testing.T, root *Bundle) (Capabilities, error) {
	t.Helper()
	var nodes []SummaryNode
	require.NoError(t, WalkDependencies(root, ParentsFirst, func(path DependencyPath, b *Bundle) error {
		crs, err := b.CRs()
		if err != nil {
			return err
		}
		children := map[string]DependencyPath{}
		for _, dep := range b.Dependencies {
			name := dep.Bundle.Manifest.Agent.Name
			children[name] = appendDependencyPath(path, name)
		}
		nodes = append(nodes, SummaryNode{Path: path, Bundle: b, CRs: crs, Children: children})
		return nil
	}))
	return SummarizeCapabilities(nodes, nil)
}

func TestSummarizeCapabilities_ExistingResources(t *testing.T) {
	cases := []struct {
		name         string
		manifests    string
		wantExisting []string
		wantErr      string
	}{
		{
			name: "class referencing an identity, an MCP server and a toolbox it does not bundle: each listed as already on the cluster",
			manifests: delegatingClassYAML("demo-agent", "  agentIdentity: github-admin\n"+
				"  mcpServers: [{name: db, ref: prod-db}]\n  sidecarToolboxes: [{name: br, ref: browser}]\n"),
			wantExisting: []string{"identity github-admin", "MCP server prod-db", "sidecar toolbox browser"},
		},
		{
			name: "tool bundle referencing an identity, sandbox tools and a sandbox class: each listed",
			manifests: delegatingClassYAML("demo-agent",
				"  toolBundles: [{name: gh, class: open, toolspecs: [gh-issues, gh-prs], agentIdentity: gh-bot}]\n"),
			wantExisting: []string{"identity gh-bot", "sandbox class open", "sandbox tool gh-issues", "sandbox tool gh-prs"},
		},
		{
			name:         "workspace source reference: listed",
			manifests:    delegatingClassYAML("demo-agent", "  workspaceSource: {ref: monorepo}\n"),
			wantExisting: []string{"workspace source monorepo"},
		},
		{
			name: "references satisfied by bundled resources: not listed as already on the cluster",
			manifests: delegatingClassYAML("demo-agent", "  agentIdentity: bot\n  mcpServers: [{name: t, ref: tracker}]\n") +
				"---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: AgentIdentity\nmetadata: {name: bot}\nspec: {}\n" +
				"---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: MCPServer\nmetadata: {name: tracker}\nspec: {server: {url: https://t.example.com/mcp}}\n",
		},
		{
			name:         "the same reference from two places: listed once",
			manifests:    delegatingClassYAML("demo-agent", "  agentIdentity: gh-bot\n  toolBundles: [{name: gh, class: open, toolspecs: [], agentIdentity: gh-bot}]\n"),
			wantExisting: []string{"identity gh-bot", "sandbox class open"},
		},
		{
			name:      "malformed mcpServers: refused rather than skipped",
			manifests: delegatingClassYAML("demo-agent", "  mcpServers: prod-db\n"),
			wantErr:   `AgentClass "demo-agent"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := dependencyBundle(t, "demo-agent")
			b.Manifests = []byte(tc.manifests)
			c, err := summarizeBundle(t, b)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantExisting, c.Existing)
			if len(tc.wantExisting) > 0 {
				assert.False(t, c.Empty(), "an agent holding existing resources never reads as granting nothing")
			}
		})
	}
}

func TestSummarizeCapabilities_ExistingSkipsDeclaredClusterDeps(t *testing.T) {
	b := dependencyBundle(t, "demo-agent")
	b.Manifests = []byte(delegatingClassYAML("demo-agent", "  toolBundles: [{name: gh, class: default, toolspecs: [gh]}]\n"))
	b.Manifest.Requires.ClusterDeps = []RequiredClusterDep{{Kind: "SpiceboxClass", Name: "default"}}
	c, err := summarizeBundle(t, b)
	require.NoError(t, err)
	assert.Equal(t, []string{"SpiceboxClass/default"}, c.ClusterDeps)
	assert.Equal(t, []string{"sandbox tool gh"}, c.Existing, "a shared resource already listed is not listed twice")
}

func TestSummarizeCapabilities_SkillSourcesAndChannels(t *testing.T) {
	b := dependencyBundle(t, "demo-agent")
	b.Manifests = append(b.Manifests, []byte("---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SkillSource\nmetadata: {name: playbooks}\n"+
		"spec: {repoURL: \"https://github.com/acme/playbooks\"}\n"+
		"---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: Skill\nmetadata: {name: inline}\nspec: {}\n")...)
	b.Manifest.Requires.Channels = []RequiredChannel{{Name: "pr-events", Kind: "github", Role: "input"}}
	c, err := summarizeBundle(t, b)
	require.NoError(t, err)
	assert.Equal(t, []string{"playbooks (https://github.com/acme/playbooks)"}, c.SkillSources, "a git-sourced skill brings outside content into the agent")
	assert.Equal(t, []string{"pr-events (github, input)"}, c.Channels)
	assert.False(t, c.Empty())
}

func TestSummarizeCapabilities_AgentsShowVersionOnce(t *testing.T) {
	child := dependencyBundle(t, "helper")
	child.Manifest.Agent.Version = "v2.0.0"
	root := dependencyBundle(t, "demo-agent", child)
	c, err := summarizeBundle(t, root)
	require.NoError(t, err)
	assert.Equal(t, []string{"helper v2.0.0"}, c.Agents, "a version that already starts with v is not shown as vv")
}

func TestSummarizeCapabilities_DelegationModes(t *testing.T) {
	cases := []struct {
		name          string
		manifests     string
		wantSubagents []string
		wantAgents    []string
		wantRules     []SubagentRule
		wantErr       string
	}{
		{
			name: "task and chat on a member already on the cluster: shown on that member",
			manifests: delegatingClassYAML("demo-agent",
				"  subagents: [billing, research]\n  subagentModes: {billing: [chat, task], research: [single_turn]}\n"),
			wantSubagents: []string{"billing (can run tasks, can chat)", "research"},
		},
		{
			name: "task on a bundled member: shown on its bundled-agents entry",
			manifests: delegatingClassYAML("demo-agent",
				"  subagents: [helper]\n  subagentModes: {helper: [task]}\n"),
			wantAgents: []string{"helper v1.0.0 (can run tasks)"},
		},
		{
			name: "selector modes: shown on the rule",
			manifests: delegatingClassYAML("demo-agent",
				"  subagentSelector: {selector: {matchLabels: {team: support}}, modes: [chat]}\n"),
			wantAgents: []string{"helper v1.0.0"},
			wantRules:  []SubagentRule{{Required: []string{"whose label team is support"}, Modes: []string{"can chat"}}},
		},
		{
			name:      "malformed subagentModes: refused rather than skipped",
			manifests: delegatingClassYAML("demo-agent", "  subagents: [billing]\n  subagentModes: {billing: task}\n"),
			wantErr:   `AgentClass "demo-agent"`,
		},
		{
			name:      "unknown mode: refused rather than shown as something it is not",
			manifests: delegatingClassYAML("demo-agent", "  subagents: [billing]\n  subagentModes: {billing: [everything]}\n"),
			wantErr:   `"everything"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := dependencyBundle(t, "demo-agent", dependencyBundle(t, "helper"))
			root.Manifests = []byte(tc.manifests)
			c, err := summarizeBundle(t, root)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantSubagents, c.Subagents)
			if tc.wantAgents != nil {
				assert.Equal(t, tc.wantAgents, c.Agents)
			}
			assert.Equal(t, tc.wantRules, c.SubagentRules)
		})
	}
}

// liveClasses is a LiveLookup over SpiceboxClasses as they are on the cluster.
func liveClasses(t *testing.T, classes map[string]string) LiveLookup {
	t.Helper()
	return func(kind, name string) (*unstructured.Unstructured, bool, error) {
		spec, ok := classes[name]
		if kind != "SpiceboxClass" || !ok {
			return nil, false, nil
		}
		crs, err := (&Bundle{Manifests: []byte("apiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata: {name: " + name + "}\nspec: " + spec + "\n")}).CRs()
		require.NoError(t, err)
		return crs[0], true, nil
	}
}

func classCR(t *testing.T, name, spec string) *unstructured.Unstructured {
	t.Helper()
	crs, err := (&Bundle{Manifests: []byte("apiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata: {name: " + name + "}\nspec: " + spec + "\n")}).CRs()
	require.NoError(t, err)
	return crs[0]
}

// A bundled copy of a shared cluster resource that already exists is not
// applied: the live one is what the agent gets, so the summary must describe
// the live one, never the bundle's spec.
func TestSummarizeCapabilities_KeptOnClusterShowsLiveSettings(t *testing.T) {
	b := dependencyBundle(t, "demo-agent")
	crs, err := b.CRs()
	require.NoError(t, err)
	b.Manifest.Requires.ClusterDeps = []RequiredClusterDep{{Kind: "SpiceboxClass", Name: "shared"}}
	node := SummaryNode{Bundle: b, CRs: crs, OnCluster: []*unstructured.Unstructured{classCR(t, "shared", "{network: {mode: none}}")}}

	t.Run("bundle says no network, live class allows egress: the live egress is shown, marked as on the cluster", func(t *testing.T) {
		c, err := SummarizeCapabilities([]SummaryNode{node}, liveClasses(t, map[string]string{"shared": "{network: {mode: allowlist, allowedHosts: [api.example.com]}}"}))
		require.NoError(t, err)
		assert.Equal(t, []string{"sandbox shared (already on your cluster): allowlist (api.example.com, recorded, not enforced per host)"}, c.Network)
		assert.Equal(t, []string{"SpiceboxClass/shared"}, c.ClusterDeps)
	})
	t.Run("live class unreadable: refused, never guessed from the bundle", func(t *testing.T) {
		boom := errors.New("apiserver unavailable")
		_, err := SummarizeCapabilities([]SummaryNode{node}, func(string, string) (*unstructured.Unstructured, bool, error) { return nil, false, boom })
		require.ErrorIs(t, err, boom)
	})
	t.Run("live class gone since planning: refused", func(t *testing.T) {
		_, err := SummarizeCapabilities([]SummaryNode{node}, liveClasses(t, nil))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "SpiceboxClass")
	})
	t.Run("no way to read the cluster: refused", func(t *testing.T) {
		_, err := SummarizeCapabilities([]SummaryNode{node}, nil)
		require.Error(t, err)
	})
}

func TestSummarizeCapabilities_SidecarToolboxOnExistingClass(t *testing.T) {
	toolbox := func(class string) string {
		return "---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SidecarToolbox\nmetadata: {name: browser}\n" +
			"spec: {source: {image: ghcr.io/example/browser:1}, sandbox: {class: " + class + "}}\n"
	}
	live := liveClasses(t, map[string]string{"egress": "{network: {mode: allowlist}}"})
	cases := []struct {
		name         string
		manifests    string
		wantExisting []string
		wantNetwork  []string
	}{
		{
			name:         "class already on the cluster: listed as existing, with its live network mode",
			manifests:    toolbox("egress"),
			wantExisting: []string{"sandbox class egress"},
			wantNetwork:  []string{"sandbox egress (already on your cluster): allowlist"},
		},
		{
			name:         "class not on the cluster: listed as missing, no network claimed",
			manifests:    toolbox("nowhere"),
			wantExisting: []string{"sandbox class nowhere (not on your cluster)"},
		},
		{
			name: "class the bundle brings: not listed as existing; the bundled class's own entry covers it",
			manifests: toolbox("open") + "---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata: {name: open}\n" +
				"spec: {network: {mode: allowlist}}\n",
			wantNetwork: []string{"sandbox open: allowlist"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := dependencyBundle(t, "demo-agent")
			b.Manifests = append(b.Manifests, []byte(tc.manifests)...)
			crs, err := b.CRs()
			require.NoError(t, err)
			c, err := SummarizeCapabilities([]SummaryNode{{Bundle: b, CRs: crs}}, live)
			require.NoError(t, err)
			assert.Equal(t, tc.wantExisting, c.Existing)
			assert.Equal(t, tc.wantNetwork, c.Network)
		})
	}
}

func TestSummarizeCapabilities_ToolBundleClassShowsLiveNetwork(t *testing.T) {
	b := dependencyBundle(t, "demo-agent")
	b.Manifests = []byte(delegatingClassYAML("demo-agent", "  toolBundles: [{name: gh, class: egress, toolspecs: [gh]}]\n"))
	crs, err := b.CRs()
	require.NoError(t, err)
	c, err := SummarizeCapabilities([]SummaryNode{{Bundle: b, CRs: crs}}, liveClasses(t, map[string]string{"egress": "{network: {mode: allowlist}}"}))
	require.NoError(t, err)
	assert.Equal(t, []string{"sandbox class egress", "sandbox tool gh"}, c.Existing)
	assert.Equal(t, []string{"sandbox egress (already on your cluster): allowlist"}, c.Network)
}
