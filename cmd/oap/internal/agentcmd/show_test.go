package agentcmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/aptest"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// TestAgentShow_DocsLine pins what `oap agent show` does with spec.docs: a
// stored value that fails the link rule is named as omitted and its bytes
// never reach the terminal. The fake client applies no CRD validation, which
// is exactly the case under test — a value that got past admission.
func TestAgentShow_DocsLine(t *testing.T) {
	cases := []struct {
		name        string
		docs        string
		contains    []string
		notContains []string
	}{
		{
			name:        "valid link: printed on the Docs line",
			docs:        "https://docs.example.com/agents/demo#usage",
			contains:    []string{"Docs:           https://docs.example.com/agents/demo#usage\n"},
			notContains: []string{"omitted"},
		},
		{
			name:        "no link: no Docs line at all",
			docs:        "",
			notContains: []string{"Docs:"},
		},
		{
			name:        "query string: omitted note, raw value not printed",
			docs:        "https://docs.example.com/agents/demo?token=s3cr3t",
			contains:    []string{"Docs:           (invalid link omitted: "},
			notContains: []string{"s3cr3t", "?token="},
		},
		{
			name:        "terminal escape sequence: omitted note, escape not printed",
			docs:        "https://docs.example.com/\x1b[2Jcleared",
			contains:    []string{"Docs:           (invalid link omitted: "},
			notContains: []string{"\x1b", "cleared"},
		},
		{
			name:        "http scheme: omitted note, raw value not printed",
			docs:        "http://docs.example.com/agents/demo",
			contains:    []string{"Docs:           (invalid link omitted: "},
			notContains: []string{"http://"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := &spiceboxv1alpha1.AgentClass{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "demo-agent"},
				Spec:       spiceboxv1alpha1.AgentClassSpec{Description: "A demo agent.", Docs: tc.docs},
			}
			out := aptest.Run(t, newAgentShowCmd(aptest.GlobalsFor(aptest.NewBundle(t, ac))), "demo-agent")

			assert.Contains(t, out, "Name:           demo-agent\n", "the rest of the class is still shown")
			for _, want := range tc.contains {
				assert.Contains(t, out, want)
			}
			for _, unwanted := range tc.notContains {
				assert.NotContains(t, out, unwanted)
			}
		})
	}
}
