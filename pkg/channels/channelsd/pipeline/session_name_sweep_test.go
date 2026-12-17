package pipeline

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/agent/goals"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/workspace"
)

// objectNameOf is an n-byte Kubernetes object name (a DNS-1123 subdomain)
// built by repeating unit, ending in an alphanumeric as such a name must.
func objectNameOf(unit string, n int) string {
	s := strings.Repeat(unit, n/len(unit)+1)[:n]
	return s[:n-1] + "z"
}

// objectNameShapes move where a composer's cut lands: plain, dashes, dash
// runs, dots, and a mix.
var objectNameShapes = []string{"a", "a-", "a--", "a.", "ab.c-"}

// sessionNameShapes are the shapes a parent session's name can take: no dots,
// which the CRD has refused at creation since the session-name rules were
// added. (A dotted parent admitted before those rules, and short enough to be
// carried in full, still gives a dotted child; that is outside the length
// limit this sweep is about.)
var sessionNameShapes = []string{"a", "a-", "a--"}

// TestEveryComposedSessionNameFitsTheLimit drives every place the platform
// composes an AgentSession name with the longest inputs it can be handed, and
// requires every result to be a name the CRD admits at creation
// (AgentSessionNameMaxLength, a DNS label) and one whose workspace sync and
// apply Jobs exist. A composer that went past the limit would have its
// sessions refused, by the platform's own CRD.
//
// Inputs run to 253 bytes, the longest an object name may be: a class or a
// Channel may be named that long, and so may a parent session created before
// any session-name rule existed.
func TestEveryComposedSessionNameFitsTheLimit(t *testing.T) {
	composers := []struct {
		name   string
		shapes []string
		fn     func(input string) string
	}{
		{name: "directly started (oap chat, oap agent run, the browser), from the class name",
			shapes: objectNameShapes, fn: spiceboxv1alpha1.NewClassSessionName},
		{name: "channel-minted root, from the Channel name", shapes: objectNameShapes, fn: func(in string) string {
			return makeSessionName(&spiceboxv1alpha1.Channel{ObjectMeta: metav1.ObjectMeta{Name: in, Namespace: "ns"}}, "thread-key")
		}},
		{name: "delegated child, from the parent session name", shapes: sessionNameShapes, fn: func(in string) string {
			// What the API server makes of the generateName (five random
			// characters), and then the child the request is named after.
			return spiceboxv1alpha1.SubagentRequestGenerateName(in) + "x7k2p" + spiceboxv1alpha1.DelegatedChildNameSuffix
		}},
		{name: "restart child (-fk), from the parent session name", shapes: sessionNameShapes, fn: func(in string) string {
			return deterministicForkName(in, 3, "edited text")
		}},
		{name: "continuation child (-ic), from the parent session name", shapes: sessionNameShapes, fn: func(in string) string {
			return deterministicInheritName(in, "follow-up text")
		}},
		{name: "takeover child (-tk), from the parent session name", shapes: sessionNameShapes, fn: func(in string) string {
			return deterministicTakeoverName(in, "user:fixture", "follow-up text")
		}},
	}
	for _, c := range composers {
		t.Run(c.name, func(t *testing.T) {
			for _, unit := range c.shapes {
				for n := 1; n <= validation.DNS1123SubdomainMaxLength; n++ {
					in := objectNameOf(unit, n)
					require.Empty(t, validation.IsDNS1123Subdomain(in), "fixture %q must be a valid object name", in)
					assertAdmissibleSessionName(t, c.fn(in), in)
				}
			}
		})
	}

	t.Run("goal run, from the occurrence digest", func(t *testing.T) {
		// The digest is fixed-size, so its two extremes cover it.
		for _, digest := range [][]byte{bytes.Repeat([]byte{0}, 16), bytes.Repeat([]byte{0xff}, 16)} {
			assertAdmissibleSessionName(t, goals.SessionName(digest), "digest")
		}
	})

	t.Run("restart chain, each generation from the last", func(t *testing.T) {
		// A child is itself restarted: the name must stay within the limit
		// however many generations deep it goes, from the longest root
		// either minting path produces.
		for _, root := range []string{
			strings.Repeat("a", 40) + "-0123abcd", // the longest channel-minted name
			spiceboxv1alpha1.NewClassSessionName(strings.Repeat("a", 253)),
		} {
			name := root
			for gen := 1; gen <= 8; gen++ {
				name = deterministicInheritName(deterministicForkName(name, gen, "edited text"), "follow-up text")
				assertAdmissibleSessionName(t, name, root)
			}
		}
	})
}

func assertAdmissibleSessionName(t *testing.T, got, from string) {
	t.Helper()
	assert.LessOrEqual(t, len(got), spiceboxv1alpha1.AgentSessionNameMaxLength, "%q (from %d-byte %q)", got, len(from), from)
	assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a DNS label", got)
	_, syncErr := workspace.SyncJobName(got)
	_, applyErr := workspace.ApplyJobName(got)
	assert.NoError(t, syncErr, "%q must have a workspace sync Job", got)
	assert.NoError(t, applyErr, "%q must have a workspace apply Job", got)
}
