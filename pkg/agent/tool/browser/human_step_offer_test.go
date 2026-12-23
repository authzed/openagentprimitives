package browser

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/browser"
	fakekind "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/fake"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/slack"
)

func sessionOn(input, output string) *spiceboxv1alpha1.AgentSession {
	s := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s"}}
	if input != "" {
		s.Spec.InputChannel = &spiceboxv1alpha1.ChannelBinding{Kind: input, Name: "in"}
	}
	if output != "" {
		s.Spec.OutputChannel = &spiceboxv1alpha1.ChannelBinding{Kind: output, Name: "out"}
	}
	return s
}

// TestOfferHumanStepCode_FollowsTheChannelKind: kind="code" is offered only
// where the person answering the session's cards can type the code back, as
// the channel kind declares it. No kind name is branched on here; the browser
// chat kind is simply the one that declares the surface today.
func TestOfferHumanStepCode_FollowsTheChannelKind(t *testing.T) {
	cases := []struct {
		name string
		sess *spiceboxv1alpha1.AgentSession
		want bool
	}{
		{name: "web chat session: offered", sess: sessionOn("browser", ""), want: true},
		{name: "slack session: not offered (buttons only)", sess: sessionOn("slack", ""), want: false},
		{name: "fake session by default: not offered", sess: sessionOn("fake", ""), want: false},
		{name: "input on web chat, cards go to slack: not offered", sess: sessionOn("browser", "slack"), want: false},
		{name: "unregistered kind: not offered", sess: sessionOn("no-such-kind", ""), want: false},
		{name: "no channel at all: not offered", sess: sessionOn("", ""), want: false},
		{name: "nil session: not offered", sess: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, OfferHumanStepCode(tc.sess))
		})
	}

	t.Run("fake session that opted into free-text answers: offered", func(t *testing.T) {
		t.Cleanup(fakekind.EnableFreeTextAnswers())
		assert.True(t, OfferHumanStepCode(sessionOn("fake", "")))
	})
}

// TestSynthesize_OfferCodeSetsTheSchemaAndTheGate: offerCode puts kind="code"
// in request_human_step's schema and lets the call through; without it the
// kind is in neither.
func TestSynthesize_OfferCodeSetsTheSchemaAndTheGate(t *testing.T) {
	for _, offer := range []bool{false, true} {
		tools, err := Synthesize(spiceboxv1alpha1.ResolvedBrowserToolbox{
			Name: "web", Ref: "web",
			Spec: spiceboxv1alpha1.BrowserToolboxSpec{Interaction: "act"},
		}, "http://127.0.0.1:1", "tok", false, nil, &fakeHumanStep{}, nil, offer)
		require.NoError(t, err)
		var hs *browserTool
		for _, tl := range tools {
			if bt := tl.(*browserTool); bt.op == requestHumanStepOp {
				hs = bt
			}
		}
		require.NotNil(t, hs)
		var schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(hs.InputSchema(), &schema))
		assert.Equal(t, offer, hs.offerCode)
		if offer {
			assert.Equal(t, []string{"confirm", "code"}, schema.Properties["kind"].Enum)
			assert.Contains(t, schema.Properties, "ref")
			assert.Contains(t, hs.Description(), `kind="code"`)
		} else {
			assert.Equal(t, []string{"confirm"}, schema.Properties["kind"].Enum)
			assert.NotContains(t, schema.Properties, "ref")
			assert.NotContains(t, hs.Description(), `kind="code"`)
		}
	}
}
