package boundedname_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

func TestShorten(t *testing.T) {
	const max = 63
	cases := []struct {
		name string
		in   string
		// want is the exact result when set; a shortened result is otherwise
		// checked for shape alone.
		want string
	}{
		{name: "one under the limit: unchanged", in: strings.Repeat("a", max-1), want: strings.Repeat("a", max-1)},
		{name: "exactly the limit: unchanged", in: strings.Repeat("a", max), want: strings.Repeat("a", max)},
		{name: "short dotted name: unchanged, dots kept", in: "team.demo-agent", want: "team.demo-agent"},
		{name: "one over the limit: prefix plus hash", in: strings.Repeat("a", max+1)},
		{
			// Pinned: a shortened name is an identity other systems may hold,
			// so it must never change for a given input.
			name: "delegated-child pod name: pinned",
			in:   "subreq-chat-fixture-agent-0123abcd-x7k2p-child-sidecar-fixture-mcp",
			want: "subreq-chat-fixture-agent-0123abcd-x7k2p-child-sidecar-d9ebfc4b",
		},
		{name: "longest object name: fits", in: strings.Repeat("a", 253)},
		{name: "cut lands on a dash: no trailing dash before the hash", in: strings.Repeat("a", 53) + "-" + strings.Repeat("b", 20)},
		{name: "dotted long name: dots become dashes", in: "team.fixture-agent." + strings.Repeat("c", 60)},
		{name: "dot beside a dash: no doubled dash", in: "team.-x." + strings.Repeat("c", 70)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := boundedname.Shorten(tc.in, max)

			if tc.want != "" {
				assert.Equal(t, tc.want, got)
			}
			assert.LessOrEqual(t, len(got), max)
			assert.Equal(t, got, boundedname.Shorten(tc.in, max), "must be a pure function of its input")
			if len(tc.in) > max {
				assert.Empty(t, validation.IsDNS1123Label(got), "a shortened name %q must be a DNS label", got)
				assert.NotContains(t, got, "--")
			}
		})
	}
}

func TestShorten_NamesSharingAKeptPrefixStayDistinct(t *testing.T) {
	prefix := strings.Repeat("a", 70)

	assert.NotEqual(t, boundedname.Shorten(prefix+"-one", 63), boundedname.Shorten(prefix+"-two", 63))
}

func TestShorten_HonoursASmallerLimit(t *testing.T) {
	for _, max := range []int{boundedname.MinMax, 20, 44, 57} {
		got := boundedname.Shorten(strings.Repeat("a", 100), max)
		assert.LessOrEqual(t, len(got), max)
		assert.Empty(t, validation.IsDNS1123Label(got))
	}
}

func TestShorten_RefusesALimitThatCannotHoldAHash(t *testing.T) {
	assert.Panics(t, func() { boundedname.Shorten(strings.Repeat("a", 100), boundedname.MinMax-1) })
	assert.NotPanics(t, func() { boundedname.Shorten("fits", 4) }, "a name that fits needs no hash")
}

func TestLabelValue(t *testing.T) {
	for _, name := range []string{
		"demo-session",
		"team.demo-agent",
		strings.Repeat("a", 63),
		strings.Repeat("a", 64),
		"team.fixture-agent." + strings.Repeat("c", 60),
		strings.Repeat("a", 253),
	} {
		got := boundedname.LabelValue(name)
		assert.Empty(t, validation.IsValidLabelValue(got), "%q must be a valid label value", got)
		if len(name) <= validation.LabelValueMaxLength {
			assert.Equal(t, name, got, "a name that fits is stamped as it is")
		}
	}
}

func TestLabelValueMaxLengthMatchesKubernetes(t *testing.T) {
	assert.Equal(t, validation.LabelValueMaxLength, boundedname.LabelValueMaxLength)
}
