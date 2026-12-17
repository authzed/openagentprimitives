package pipeline

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// childNamers are the three ways channelsd names a session after its parent.
var childNamers = map[string]func(parent string) string{
	"restart (-fk)":      func(p string) string { return deterministicForkName(p, 3, "edited text") },
	"continuation (-ic)": func(p string) string { return deterministicInheritName(p, "follow-up text") },
	"takeover (-tk)":     func(p string) string { return deterministicTakeoverName(p, "user:fixture", "follow-up text") },
}

// A new session's name may not pass AgentSessionNameMaxLength (54). Each
// restart, continuation or takeover names the child after its parent plus nine
// bytes: without a bound a channel-minted name (up to 49) is past the limit by
// its first generation, and the child is refused. A parent that leaves room is
// carried in full.
func TestChildSessionNames_FitASessionName(t *testing.T) {
	cases := []struct {
		name     string
		parent   string
		wantFull bool
	}{
		{name: "short parent: carried in full", parent: "sess", wantFull: true},
		{name: "44 bytes: carried in full", parent: strings.Repeat("a", 44), wantFull: true},
		{name: "45 bytes, exactly the room there is: carried in full", parent: strings.Repeat("a", 45), wantFull: true},
		{name: "46 bytes: prefix plus hash", parent: strings.Repeat("a", 46)},
		{name: "49 bytes, the longest channel-minted name: prefix plus hash", parent: strings.Repeat("a", 40) + "-0123abcd"},
		{name: "54 bytes, the longest new session name: prefix plus hash", parent: strings.Repeat("a", 54)},
		{name: "63 bytes, a session named under the old limit: prefix plus hash", parent: strings.Repeat("a", 63)},
	}
	for kind, namer := range childNamers {
		for _, tc := range cases {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				got := namer(tc.parent)

				assert.LessOrEqual(t, len(got), spiceboxv1alpha1.AgentSessionNameMaxLength)
				assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a DNS label", got)
				assert.Equal(t, got, namer(tc.parent), "a duplicate trigger must compute the same name")
				if tc.wantFull {
					assert.True(t, strings.HasPrefix(got, tc.parent+"-"), "%q must carry its parent %q in full", got, tc.parent)
					assert.Len(t, got, len(tc.parent)+spiceboxv1alpha1.RestartChildSuffixLen)
				}
			})
		}
	}
}

// A plain cut is not injective: two parents sharing their first 45 bytes,
// given the same text, would be handed the same child.
func TestChildSessionNames_ParentsSharingAPrefixStayDistinct(t *testing.T) {
	prefix := strings.Repeat("a", 56)
	for kind, namer := range childNamers {
		t.Run(kind, func(t *testing.T) {
			assert.NotEqual(t, namer(prefix+"-one"), namer(prefix+"-two"))
		})
	}
}

// Names never grow past the limit however many times a session is restarted.
func TestChildSessionNames_StayBoundedAcrossGenerations(t *testing.T) {
	name := strings.Repeat("a", 40) + "-0123abcd" // the longest channel-minted name
	for gen := 1; gen <= 6; gen++ {
		name = deterministicForkName(name, gen, "edited text")
		assert.LessOrEqual(t, len(name), spiceboxv1alpha1.AgentSessionNameMaxLength, "generation %d: %q", gen, name)
		assert.Empty(t, validation.IsDNS1123Label(name), "generation %d: %q", gen, name)
	}
}

// A Channel's name is a DNS subdomain: up to 253 bytes, dots allowed. The
// session minted for it must still be a DNS label.
func TestMakeSessionName_IsADNSLabel(t *testing.T) {
	cases := []struct {
		name    string
		channel string
		want    string // exact prefix when set
	}{
		{name: "short name: unchanged prefix", channel: "demo-channel", want: "demo-channel-"},
		{name: "underscores become dashes", channel: "demo_channel", want: "demo-channel-"},
		{name: "dots become dashes", channel: "team.demo.channel", want: "team-demo-channel-"},
		{name: "40 bytes: kept whole", channel: strings.Repeat("a", 40), want: strings.Repeat("a", 40) + "-"},
		{name: "41 bytes: cut to 40", channel: strings.Repeat("a", 41), want: strings.Repeat("a", 40) + "-"},
		{name: "longest object name", channel: strings.Repeat("a", 253)},
		{name: "a dot where the cut lands", channel: strings.Repeat("a", 39) + "." + strings.Repeat("b", 20)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := &spiceboxv1alpha1.Channel{ObjectMeta: metav1.ObjectMeta{Name: tc.channel, Namespace: "ns"}}

			got := makeSessionName(ch, "thread-key")

			assert.LessOrEqual(t, len(got), spiceboxv1alpha1.AgentSessionNameMaxLength)
			assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a DNS label", got)
			if tc.want != "" {
				assert.True(t, strings.HasPrefix(got, tc.want), "%q must start with %q", got, tc.want)
			}
		})
	}
	a := &spiceboxv1alpha1.Channel{ObjectMeta: metav1.ObjectMeta{Name: "team.demo", Namespace: "ns"}}
	b := &spiceboxv1alpha1.Channel{ObjectMeta: metav1.ObjectMeta{Name: "team-demo", Namespace: "ns"}}
	assert.NotEqual(t, makeSessionName(a, "k"), makeSessionName(b, "k"),
		"channels that differ only in a dot must not share a session")
}
