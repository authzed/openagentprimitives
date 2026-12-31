package clidocs

import (
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerate(t *testing.T) {
	root := &cobra.Command{Use: "oap", Short: "the CLI"}
	root.PersistentFlags().StringP("namespace", "n", "", "Kubernetes namespace")

	agent := &cobra.Command{Use: "agent", Short: "Manage agents"}
	run := &cobra.Command{
		Use:     "run <agent-class>",
		Short:   "Run a session",
		Example: "oap agent run pirate --prompt hi",
		RunE:    func(*cobra.Command, []string) error { return nil },
	}
	run.Flags().String("prompt", "", "Inline prompt with <braces> and {curly}")
	run.Flags().Bool("no-tail", false, "Apply and exit")
	hidden := &cobra.Command{Use: "secret", Hidden: true}
	agent.AddCommand(run, hidden)
	root.AddCommand(agent)

	dir := t.TempDir()
	require.NoError(t, Generate(root, dir))

	overB, err := os.ReadFile(filepath.Join(dir, "cli-reference.mdx"))
	require.NoError(t, err)
	over := string(overB)
	assert.Contains(t, over, "section: 'Reference'")
	assert.Contains(t, over, "group: 'CLI'")
	assert.Contains(t, over, "[`oap agent`](/docs/oap-agent)", "family listed in overview")
	assert.Contains(t, over, "--namespace", "global persistent flags rendered on the overview")

	famB, err := os.ReadFile(filepath.Join(dir, "oap-agent.mdx"))
	require.NoError(t, err)
	fam := string(famB)
	assert.Contains(t, fam, "title: 'oap agent'")
	assert.Contains(t, fam, "description: 'oap agent: Manage agents. Every subcommand, flag, and example, generated from the CLI.'",
		"description names the command and what the page holds")
	assert.Contains(t, fam, "`oap agent run <agent-class>`", "usage heading is backtick-wrapped so <args> stay literal")
	assert.Contains(t, fam, "--prompt string", "local flag rendered")
	assert.Contains(t, fam, "oap agent run pirate", "example rendered")
	assert.NotContains(t, fam, "secret", "hidden subcommand skipped")
	assert.NotContains(t, fam, "--namespace", "inherited persistent flags not repeated per command")

	_, statErr := os.Stat(filepath.Join(dir, "oap-secret.mdx"))
	assert.True(t, os.IsNotExist(statErr), "no page for a hidden family")
}

func TestFamilyDescription(t *testing.T) {
	const tail = "Every subcommand, flag, and example, generated from the CLI."
	cases := []struct {
		name  string
		short string
		want  string
	}{
		{name: "lowercase: first letter capitalized", short: "verify the install", want: "oap x: Verify the install. " + tail},
		{name: "trailing period: not doubled", short: "Manage agents.", want: "oap x: Manage agents. " + tail},
		{name: "leading multi-byte rune: capitalized whole", short: "élan mode", want: "oap x: Élan mode. " + tail},
		{name: "empty Short: command and tail only", short: "", want: "oap x: " + tail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := familyDescription(&cobra.Command{Use: "x", Short: tc.short})
			assert.Equal(t, tc.want, got)
			assert.True(t, utf8.ValidString(got), "valid UTF-8")
		})
	}
}

func TestGeneratePrunesOrphanedPagesOnly(t *testing.T) {
	root := &cobra.Command{Use: "oap", Short: "the CLI"}
	root.AddCommand(&cobra.Command{Use: "agent", Short: "Manage agents"})

	dir := t.TempDir()
	for _, name := range []string{"oap-removed.mdx", "crd-x.mdx", "guide.mdx", "oap-notes.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644))
	}
	require.NoError(t, Generate(root, dir))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t,
		[]string{"cli-reference.mdx", "oap-agent.mdx", "crd-x.mdx", "guide.mdx", "oap-notes.txt"}, names,
		"the orphaned family page is deleted; pages the generator does not own are kept")
}

func TestOwns(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"cli-reference.mdx", true},
		{"oap-agent.mdx", true},
		{"crd-agentclass.mdx", false},
		{"getting-started.mdx", false},
		{"oap-agent.md", false},
	}
	for _, tc := range cases {
		label := tc.name + ": not owned"
		if tc.want {
			label = tc.name + ": owned"
		}
		t.Run(label, func(t *testing.T) {
			assert.Equal(t, tc.want, Owns(tc.name))
		})
	}
}
