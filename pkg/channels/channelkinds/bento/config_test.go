package bento

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/warpstreamlabs/bento/public/service"
	"gopkg.in/yaml.v3"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// TestBuildStreamYAML_ReachesBentoUnchanged reads the document the way the
// listener does, through Bento's own StreamBuilder, and checks both halves of
// "the mapping survived": the parser behind it recovers the exact text the
// Channel declared, and running it produces the message that text describes. A comparison against the
// YAML alone would pass a document Bento reads differently.
func TestBuildStreamYAML_ReachesBentoUnchanged(t *testing.T) {
	cases := []struct {
		name           string
		mapping        string
		wantBody       string
		wantRoutingKey string
	}{
		{
			name:     "single line: the message is the assigned string",
			mapping:  `root = "Refresh."`,
			wantBody: "Refresh.",
		},
		{
			name:           "two lines: both statements run",
			mapping:        "root = \"Refresh.\"\nmeta routing_key = \"x\"",
			wantBody:       "Refresh.",
			wantRoutingKey: "x",
		},
		{
			name:           "trailing newline, as a `|` block in a manifest leaves: both statements run",
			mapping:        "root = \"Refresh.\"\nmeta routing_key = \"x\"\n",
			wantBody:       "Refresh.",
			wantRoutingKey: "x",
		},
		{
			name:           "blank line between statements, the workaround for the folded newline: still runs",
			mapping:        "root = \"Refresh.\"\n\nmeta routing_key = \"x\"",
			wantBody:       "Refresh.",
			wantRoutingKey: "x",
		},
		{
			name:           "leading and repeated blank lines: both statements run",
			mapping:        "\n\nroot = \"Refresh.\"\n\n\nmeta routing_key = \"x\"\n\n",
			wantBody:       "Refresh.",
			wantRoutingKey: "x",
		},
		{
			name:           "single quotes: kept as written, not doubled",
			mapping:        "root = \"It's the team's digest.\"\nmeta routing_key = \"o'clock\"",
			wantBody:       "It's the team's digest.",
			wantRoutingKey: "o'clock",
		},
		{
			name:           "comments: end at their own line instead of swallowing the next statement",
			mapping:        "# what the agent is told: every week\nroot = \"Refresh.\" # inline\n# one session\nmeta routing_key = \"x\"",
			wantBody:       "Refresh.",
			wantRoutingKey: "x",
		},
		{
			name:           "indented continuation, tabs and CRLF: both statements run",
			mapping:        "root = if true {\r\n\t\"Refresh.\"\r\n} else {\r\n  \"never\"\r\n}\r\nmeta routing_key = \"x\"",
			wantBody:       "Refresh.",
			wantRoutingKey: "x",
		},
		{
			name:     "escapes and YAML punctuation: kept as written",
			mapping:  `root = "a: b\n- c \"d\" {e} %f é"`,
			wantBody: "a: b\n- c \"d\" {e} %f é",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &fakeInboundSink{}
			SetInboundSink(sink)
			t.Cleanup(func() { SetInboundSink(nil) })

			ch := &spiceboxv1alpha1.Channel{}
			ch.Namespace = "default"
			ch.Name = "test-bento"
			ch.Spec.AuthzSubject = "service:test-bot"
			ch.Spec.Bento = &spiceboxv1alpha1.BentoChannelConfig{
				Generate: &spiceboxv1alpha1.BentoGenerateConfig{
					Mapping:  tc.mapping,
					Interval: "@every 10ms",
					Count:    1,
				},
			}
			doc, err := buildStreamYAML(ch)
			require.NoError(t, err, "buildStreamYAML")

			b := service.NewStreamBuilder()
			require.NoError(t, b.SetYAML(doc), "Bento must accept the document")

			// yaml.v3 is the parser behind SetYAML. Bento's own AsYAML cannot
			// answer this: it re-emits, and loses a leading newline doing so.
			var held struct {
				Input struct {
					Generate struct {
						Mapping, Interval string
						Count             int64
					}
				}
			}
			require.NoError(t, yaml.Unmarshal([]byte(doc), &held))
			gen := ch.Spec.Bento.Generate
			assert.Equal(t, gen.Mapping, held.Input.Generate.Mapping, "mapping")
			assert.Equal(t, gen.Interval, held.Input.Generate.Interval, "interval")
			assert.Equal(t, gen.Count, held.Input.Generate.Count, "count")

			stream, err := b.Build()
			require.NoError(t, err, "Build")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, stream.Run(ctx), "the stream must run its one tick and finish")

			assert.Equal(t, []InboundMessage{{
				ChannelNamespace: "default",
				ChannelName:      "test-bento",
				ChannelKind:      "bento",
				Body:             tc.wantBody,
				AuthzSubject:     "service:test-bot",
				RoutingKey:       tc.wantRoutingKey,
			}}, sink.snapshot())
		})
	}
}
