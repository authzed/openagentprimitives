package v1alpha1

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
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
		{name: "34 bytes, one under the room there is: named in full", parent: strings.Repeat("a", 34), wantParent: true},
		{name: "35 bytes, exactly the room there is: named in full", parent: strings.Repeat("a", 35), wantParent: true},
		{name: "36 bytes, one over: prefix plus hash", parent: strings.Repeat("a", 36)},
		{name: "49 bytes, the longest channel-minted name: prefix plus hash", parent: strings.Repeat("a", 40) + "-0123abcd"},
		{name: "54 bytes, the longest new session name: prefix plus hash", parent: strings.Repeat("a", AgentSessionNameMaxLength)},
		{name: "63 bytes, a session named under the old limit: prefix plus hash", parent: strings.Repeat("a", 63)},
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

// A session started directly is named after its class, and a class may be
// named with far more than a session may: 253 bytes, and dots. Whatever the
// class is called, the name must be one the CRD admits AND must leave room for
// the "-chan" Channel derived from it, whose name is stamped on the session as
// a label value. A class name that already fit keeps the shape it always had.
func TestNewClassSessionName(t *testing.T) {
	cases := []struct {
		name       string
		class      string
		wantPrefix string // "" when the class name has to be shortened
	}{
		{name: "short class: named in full", class: "demo-agent", wantPrefix: "demo-agent-"},
		{name: "45 bytes, exactly the room there is: named in full", class: strings.Repeat("a", 45), wantPrefix: strings.Repeat("a", 45) + "-"},
		{name: "46 bytes, one over: prefix plus hash", class: strings.Repeat("a", 46)},
		{name: "short dotted class: dots become dashes", class: "team.demo-agent", wantPrefix: "team-demo-agent-"},
		{name: "100 bytes with dots: prefix plus hash, no dot", class: strings.Repeat("team.agent", 10)},
		{name: "253 bytes, the longest a class may be named: prefix plus hash", class: strings.Repeat("a", 253)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NewClassSessionName(tc.class)

			assert.LessOrEqual(t, len(got), AgentSessionNameMaxLength)
			assert.NotContains(t, got, ".")
			assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a DNS label", got)
			assert.Empty(t, validation.IsValidLabelValue(got+SessionChannelNameSuffix),
				"the Channel derived from %q is stamped on the session as a label value", got)

			require.Greater(t, len(got), classSessionRandomLen)
			prefix, random := got[:len(got)-classSessionRandomLen], got[len(got)-classSessionRandomLen:]
			assert.Regexp(t, `^[0-9a-f]{8}$`, random)
			again := NewClassSessionName(tc.class)
			assert.Equal(t, prefix, again[:len(again)-classSessionRandomLen],
				"everything before the random characters must be a pure function of the class")
			assert.NotEqual(t, got, again, "two sessions of one class must not share a name")
			if tc.wantPrefix != "" {
				assert.Equal(t, tc.wantPrefix, prefix)
			}
		})
	}
}

func TestNewClassSessionName_LongClassesSharingAPrefixStayDistinct(t *testing.T) {
	prefix := strings.Repeat("a", 60)

	assert.NotEqual(t, classSessionPrefix(prefix+"-one"), classSessionPrefix(prefix+"-two"))
}

// The CRD's creation rule and AgentSessionNameMaxLength are the same limit in
// two places: a marker on the type, which cannot name a Go constant, and the
// constant every composer is sized against. If they part, either the platform
// composes names its own CRD refuses, or the CRD admits names whose workspace
// Jobs cannot be created. Both the marker and the generated CRD are checked.
func TestAgentSessionNameRuleMatchesTheLimit(t *testing.T) {
	assert.Equal(t, 54, AgentSessionNameMaxLength,
		"63 (a Job name, a label value) less len(\"ws-apply-\"), the longer workspace Job prefix")
	rule := fmt.Sprintf("oldSelf.hasValue() || self.metadata.name.size() <= %d", AgentSessionNameMaxLength)
	message := fmt.Sprintf("metadata.name must be at most %d characters", AgentSessionNameMaxLength)
	for _, path := range []string{"agentsession_types.go", "../../../config/crds/agentprimitives.authzed.com_agentsessions.yaml"} {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.True(t, strings.Contains(string(raw), rule), "%s must carry the rule %q", path, rule)
		assert.True(t, strings.Contains(string(raw), message), "%s must state %q", path, message)
	}
}

// The child of a SubagentRequest is "<request>-child" whenever that fits, and
// a request named by an older runner (up to 57 bytes) still gets a child the
// CRD admits.
func TestDelegatedChildName(t *testing.T) {
	const random = "x7k2p"
	cases := []struct {
		name    string
		request string
		want    string // "" when the name has to be shortened
	}{
		{name: "short request: <request>-child", request: "subreq-demo-parent-" + random, want: "subreq-demo-parent-" + random + "-child"},
		{name: "48 bytes, the longest the current composer makes: exactly 54, unchanged",
			request: SubagentRequestGenerateName(strings.Repeat("p", 35)) + random,
			want:    SubagentRequestGenerateName(strings.Repeat("p", 35)) + random + "-child"},
		{name: "49 bytes: shortened to fit", request: strings.Repeat("r", 49)},
		{name: "57 bytes, the longest an older runner made: shortened to fit",
			request: "subreq-" + strings.Repeat("p", 44) + "-" + random},
		{name: "253 bytes: shortened to fit", request: strings.Repeat("r", 253)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DelegatedChildName(tc.request)

			assert.LessOrEqual(t, len(got), AgentSessionNameMaxLength)
			assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a DNS label", got)
			assert.True(t, strings.HasSuffix(got, DelegatedChildNameSuffix), "%q", got)
			assert.Equal(t, got, DelegatedChildName(tc.request), "must be a pure function of the request")
			if tc.want != "" {
				assert.Equal(t, tc.want, got)
			}
		})
	}
	prefix := "subreq-" + strings.Repeat("p", 44)
	assert.NotEqual(t, DelegatedChildName(prefix+"-aaaaa"), DelegatedChildName(prefix+"-bbbbb"),
		"two requests sharing the kept prefix must not share a child")

	// Not injective, and documented here so nobody relies on it being so: a
	// shortened name is itself the plain child name of a shorter request. The
	// SubagentRequest controller is what keeps one request from adopting the
	// other's child (it checks the controller owner reference).
	longRequest := "subreq-" + strings.Repeat("p", 44) + "-ab12c"
	shortRequest := "subreq-pppppppppppppppppppppppppppppppp-31d2d8f7"
	assert.Equal(t, shortRequest+"-child", DelegatedChildName(longRequest))
	assert.Equal(t, shortRequest+"-child", DelegatedChildName(shortRequest))
}

// A restart marker written by a channelsd on an older release names its child
// with the parent carried whole up to 54 bytes. The operator names that child
// as the current composer would for the same marker, so it fits, and every
// marker a current channelsd writes is used exactly as written.
func TestRestartChildNameFromMarker(t *testing.T) {
	const suffix = "-fkabc123"
	parent50 := strings.Repeat("p", 50)
	parent60 := strings.Repeat("q", 60) // a session admitted under the old 63-byte limit
	cases := []struct {
		name   string
		parent string
		target string
		want   string
	}{
		{name: "current marker for a short parent: unchanged",
			parent: "demo-parent", target: "demo-parent" + suffix, want: "demo-parent" + suffix},
		{name: "current marker for a 50-byte parent: unchanged",
			parent: parent50, target: RestartChildName(parent50, suffix), want: RestartChildName(parent50, suffix)},
		{name: "older marker for a 50-byte parent (59 bytes): the current composer's name",
			parent: parent50, target: parent50 + suffix, want: RestartChildName(parent50, suffix)},
		{name: "older marker for a 60-byte parent: the current composer's name",
			parent: parent60, target: boundedname.Shorten(parent60, 54) + suffix, want: RestartChildName(parent60, suffix)},
		{name: "over-long target of any other shape: shortened as a whole",
			parent: "demo-parent", target: strings.Repeat("x", 60), want: boundedname.Shorten(strings.Repeat("x", 60), 54)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RestartChildNameFromMarker(tc.parent, tc.target)

			assert.Equal(t, tc.want, got)
			assert.LessOrEqual(t, len(got), AgentSessionNameMaxLength)
			assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a DNS label", got)
			assert.Equal(t, got, RestartChildNameFromMarker(tc.parent, tc.target), "must be a pure function of the marker")
		})
	}
	for _, mode := range []string{"-fk", "-ic", "-tk"} {
		assert.NotEqual(t,
			RestartChildNameFromMarker(parent50, parent50+mode+"aaaaaa"),
			RestartChildNameFromMarker(parent50, parent50+mode+"bbbbbb"),
			"two markers on one parent must not share a child")
	}
}
