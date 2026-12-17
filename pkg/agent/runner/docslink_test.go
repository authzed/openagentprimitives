package runner_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestDocsURLOf(t *testing.T) {
	cases := []struct {
		name  string
		class *spiceboxv1alpha1.AgentClass
		want  string
	}{
		{
			name:  "valid link: returned",
			class: &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{Docs: "https://docs.example.com/agents"}},
			want:  "https://docs.example.com/agents",
		},
		{name: "no link: empty", class: &spiceboxv1alpha1.AgentClass{}},
		{name: "nil class: empty"},
		{
			name:  "link with a query string: logged and dropped",
			class: &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{Docs: "https://docs.example.com/agents?token=abc"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			got := runner.DocsURLOf(slog.New(slog.NewTextHandler(&logged, nil)), tc.class)
			assert.Equal(t, tc.want, got)
			invalid := tc.class != nil && tc.class.Spec.Docs != "" && tc.want == ""
			assert.Equal(t, invalid, logged.Len() > 0, "a dropped link is logged, and nothing else is")
		})
	}
}

func TestComposeSystem_DocsLinkSection(t *testing.T) {
	const docsURL = "https://docs.example.com/agents/triage#usage"
	got := runner.ComposeSystem("USER-PROMPT-MARKER", nil, nil, nil, nil, nil,
		runner.WithDocsURL(docsURL))

	iDocs := strings.Index(got, "\n\n## Documentation for this agent\n\n")
	iUser := strings.Index(got, "\n---\n\nUSER-PROMPT-MARKER")
	require.NotEqual(t, -1, iDocs, "the section renders as a ## heading:\n%s", got)
	require.NotEqual(t, -1, iUser)
	assert.Less(t, iDocs, iUser, "the section precedes the divider and the class prompt")
	assert.Contains(t, got, " "+docsURL+" ",
		"the link stands alone between spaces, so no sentence punctuation is glued onto it")
	assert.Contains(t, got, "When someone asks how to use you")
}

func TestComposeSystem_NoDocsLinkSectionWithoutALink(t *testing.T) {
	plain := runner.ComposeSystem("hi", nil, nil, nil, nil, nil)
	assert.NotContains(t, plain, "## Documentation for this agent")
	empty := runner.ComposeSystem("hi", nil, nil, nil, nil, nil, runner.WithDocsURL(""))
	assert.Equal(t, plain, empty, "an empty link is byte-identical to no option at all")
}
