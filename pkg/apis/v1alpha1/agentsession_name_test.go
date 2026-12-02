package v1alpha1

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/validation"
)

// A delegation's names form a chain: the SubagentRequest is the generateName
// plus five random characters, the child session is that plus "-child", and
// the child's inbox Channel (also a label value on the child) is that plus
// "-inbox". Every link must be a DNS label at every parent length, a child of
// a child included, and a parent that leaves room must appear in full so every
// name that worked before is still computed the same way.
func TestSubagentRequestGenerateName(t *testing.T) {
	const random = "x7k2p"
	cases := []struct {
		name       string
		parent     string
		wantParent bool // the parent's whole name appears in the result
	}{
		{name: "short parent: named in full", parent: "demo-lead-0123abcd", wantParent: true},
		{name: "43 bytes, one under the room there is: named in full", parent: strings.Repeat("a", 43), wantParent: true},
		{name: "44 bytes, exactly the room there is: named in full", parent: strings.Repeat("a", 44), wantParent: true},
		{name: "45 bytes, one over: prefix plus hash", parent: strings.Repeat("a", 45)},
		{name: "49 bytes, the longest channel-minted name: prefix plus hash", parent: strings.Repeat("a", 40) + "-0123abcd"},
		{name: "63 bytes, the longest session name: prefix plus hash", parent: strings.Repeat("a", AgentSessionNameMaxLength)},
		{
			name:   "a delegated child delegating again: prefix plus hash",
			parent: SubagentRequestGenerateName(strings.Repeat("a", AgentSessionNameMaxLength)) + random + DelegatedChildNameSuffix,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			generateName := SubagentRequestGenerateName(tc.parent)

			assert.LessOrEqual(t, len(generateName), 58,
				"past 58 bytes the API server cuts a generateName itself, with no hash")
			request := generateName + random
			for _, derived := range []string{request, request + DelegatedChildNameSuffix, request + DelegatedInboxNameSuffix} {
				assert.LessOrEqual(t, len(derived), AgentSessionNameMaxLength, "%q", derived)
				assert.Empty(t, validation.IsDNS1123Label(derived), "%q must be a DNS label", derived)
			}
			assert.Equal(t, generateName, SubagentRequestGenerateName(tc.parent), "must be a pure function of the parent")
			if tc.wantParent {
				assert.Equal(t, "subreq-"+tc.parent+"-", generateName)
			}
		})
	}
}

func TestSubagentRequestGenerateName_ParentsSharingAPrefixStayDistinct(t *testing.T) {
	prefix := strings.Repeat("a", 50)

	assert.NotEqual(t, SubagentRequestGenerateName(prefix+"-one"), SubagentRequestGenerateName(prefix+"-two"))
}
