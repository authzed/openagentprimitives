package capability

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/outputbind"

	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/bento"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/fake"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/slack"
)

// inputChannel builds a role=input Channel of kind, with the bento schedule
// block set only when scheduled.
func inputChannel(kind, name string, scheduled bool) *spiceboxv1alpha1.Channel {
	ch := &spiceboxv1alpha1.Channel{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       spiceboxv1alpha1.ChannelSpec{Kind: kind, Role: spiceboxv1alpha1.ChannelRoleInput},
	}
	if kind == "bento" {
		ch.Spec.Bento = &spiceboxv1alpha1.BentoChannelConfig{}
		if scheduled {
			ch.Spec.Bento.Generate = &spiceboxv1alpha1.BentoGenerateConfig{
				Mapping: `root = "send the weekly digest"`, Interval: "168h",
			}
		}
	}
	return ch
}

// sessionFrom builds the AgentSession the channelsd pipeline would create for
// an inbound on ch under key: bound to ch, and carrying the opening line the
// input kind gave for it, when it gave one. The line is derived through the
// production outputbind.SessionOpening rather than written by hand, so each
// case below tests the kind's real answer for its Channel.
func sessionFrom(t *testing.T, ch *spiceboxv1alpha1.Channel, key string) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-session", Namespace: ch.Namespace, Annotations: map[string]string{}},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			InputChannel: &spiceboxv1alpha1.ChannelBinding{Name: ch.Name, Kind: ch.Spec.Kind, Key: key},
		},
	}
	if opening, ok := outputbind.SessionOpening(ch, key, "", nil); ok {
		sess.Annotations[spiceboxv1alpha1.AnnotationSessionOpening] = opening
	}
	return sess
}

// TestOpeningSummaryCapability_OfferedOnlyToASessionWithAnOpening is the gate
// stated directly: update_opening_summary exists for a session exactly when
// that session was given an opening line to enrich. A human who starts an agent
// by typing in Slack must never see it, and neither must a triggered session
// whose kind could describe SOME triggers but had nothing to say about this
// one — a bento Channel with no schedule.
func TestOpeningSummaryCapability_OfferedOnlyToASessionWithAnOpening(t *testing.T) {
	cases := []struct {
		name        string
		ch          *spiceboxv1alpha1.Channel
		key         string
		wantOffered bool
	}{
		{
			name:        "bento Channel with a schedule: has an opening line, offered",
			ch:          inputChannel("bento", "weekly-digest", true),
			key:         "cron:weekly-digest:1",
			wantOffered: true,
		},
		{
			name: "bento Channel with no generate block: no opening line, not offered",
			ch:   inputChannel("bento", "inbound-hook", false),
			key:  "hook:inbound-hook:1",
		},
		{
			name:        "github pull request: has an opening line, offered",
			ch:          inputChannel("github", "gh", false),
			key:         "pr:demo-org/demo-repo#2",
			wantOffered: true,
		},
		{
			name: "github key naming no pull request: no opening line, not offered",
			ch:   inputChannel("github", "gh", false),
			key:  "not-a-pull-request",
		},
		{
			name: "human-started Slack session: no opening line, not offered",
			ch:   inputChannel("slack", "eng", false),
			key:  "thread:C1:1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := sessionFrom(t, tc.ch, tc.key)

			tools, skip := openingSummaryCapability{}.Offer(OfferContext{Session: sess, Binding: sess.Spec.InputChannel})

			assert.Nil(t, skip)
			if !tc.wantOffered {
				assert.Empty(t, tools)
				return
			}
			if assert.Len(t, tools, 1) {
				assert.Equal(t, "update_opening_summary", tools[0].Name())
			}
		})
	}
}

// TestOpeningSummaryCapability_NotOfferedWithoutASession covers the two
// contexts that have no session to read an opening from at all.
func TestOpeningSummaryCapability_NotOfferedWithoutASession(t *testing.T) {
	tools, skip := openingSummaryCapability{}.Offer(OfferContext{Binding: nil})
	assert.Nil(t, skip)
	assert.Empty(t, tools, "not channel-attached")

	tools, skip = openingSummaryCapability{}.Offer(OfferContext{
		Binding: &spiceboxv1alpha1.ChannelBinding{Kind: "bento", Name: "weekly-digest"},
	})
	assert.Nil(t, skip)
	assert.Empty(t, tools, "a binding of a describing kind is not, by itself, an opening line")
}
