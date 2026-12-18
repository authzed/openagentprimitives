package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkey"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// A fresh mint is named deterministically from (channel, key), so its Create
// can meet a session already under that name. channelsd joins it only when it
// provably minted it for this same conversation: its channel labels AND its
// creator mark, which only channelsd and the operator may write. Anything
// else — a session someone made under the name, with or without forged labels
// — gets neither the message nor started_by, and the person is told.
func TestFreshMint_JoinsOnlyASessionMintedForThisConversation(t *testing.T) {
	const key = "dm:U1"
	ctx := context.Background()
	keyLabel := channelkey.LabelValue(key)
	conversationLabels := func(ch *spiceboxv1alpha1.Channel) map[string]string {
		return map[string]string{
			spiceboxv1alpha1.LabelChannelName: ch.Name,
			spiceboxv1alpha1.LabelChannelKey:  keyLabel,
		}
	}
	mark := func(channel, label string) map[string]string {
		return map[string]string{
			spiceboxv1alpha1.AnnotationChannelsdMintedFor: spiceboxv1alpha1.ChannelsdMintMarkFor(channel, label),
		}
	}

	cases := []struct {
		name        string
		labels      func(ch *spiceboxv1alpha1.Channel) map[string]string
		annotations func(ch *spiceboxv1alpha1.Channel) map[string]string
		wantJoin    bool
	}{
		{
			name:   "another replica's mint of this conversation (labels and mark): joined",
			labels: conversationLabels,
			annotations: func(ch *spiceboxv1alpha1.Channel) map[string]string {
				return mark(ch.Name, keyLabel)
			},
			wantJoin: true,
		},
		{
			name: "a session someone made under the name, no labels and no mark: refused",
		},
		{
			// Also the shape of a session channelsd minted before the mark
			// existed: nothing distinguishes the two, so both are refused.
			name:   "conversation labels but no mark (a forged-label squatter, or a pre-mark mint): refused",
			labels: conversationLabels,
		},
		{
			name:   "marked for a different conversation on this channel: refused",
			labels: conversationLabels,
			annotations: func(ch *spiceboxv1alpha1.Channel) map[string]string {
				return mark(ch.Name, channelkey.LabelValue("dm:U2"))
			},
		},
		{
			name: "marked for this conversation but labelled for another: refused",
			labels: func(*spiceboxv1alpha1.Channel) map[string]string {
				return map[string]string{
					spiceboxv1alpha1.LabelChannelName: "other-channel",
					spiceboxv1alpha1.LabelChannelKey:  keyLabel,
				}
			},
			annotations: func(ch *spiceboxv1alpha1.Channel) map[string]string {
				return mark(ch.Name, keyLabel)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			name := makeSessionName(ch, key)
			held := &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ch.Namespace},
				Spec: spiceboxv1alpha1.AgentSessionSpec{
					Class:  "ac1",
					Prompt: spiceboxv1alpha1.PromptSource{Inline: "the holder's own prompt"},
				},
			}
			if tc.labels != nil {
				held.Labels = tc.labels(ch)
			}
			if tc.annotations != nil {
				held.Annotations = tc.annotations(ch)
			}
			p, az, mem, nats, cli := newPipeline(t, ch, held)
			// Correlation must not find it — either because it carries no
			// labels, or because (as for a replica's just-created session) it
			// landed after this replica's List.
			p.K8s = hiddenFromCorrelation(cli, name)

			dec, err := p.Deliver(ctx, channelkinds.InboundEvent{
				Channel:     ch,
				ExternalIDs: channelkinds.ExternalIdentity{Kind: "fake", ExternalID: "U1", Email: "a@example.com"},
				ChannelKey:  key,
				MessageText: "my private question",
			})
			require.NoError(t, err)

			var after spiceboxv1alpha1.AgentSession
			require.NoError(t, cli.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: name}, &after))
			assert.Equal(t, "the holder's own prompt", after.Spec.Prompt.Inline, "the session under the name is never rewritten")

			if tc.wantJoin {
				assert.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)
				assert.Equal(t, name, dec.Session.Name, "the inbound joins the conversation's session")
				assert.Equal(t, 1, az.startedByCalls, "the joiner is recorded as a starter of its own conversation")
				return
			}

			assert.Equal(t, channelkinds.OutcomeRefused, dec.Outcome)
			require.NotNil(t, dec.Notice, "a refused message must be surfaced to the person, never dropped silently")
			assert.Equal(t, categories.SessionNameHeld, dec.Notice.Category())
			assert.Zero(t, az.startedByCalls, "no started_by may be written for a session not minted for this person")
			assert.Empty(t, dec.Session.Name, "the decision names no session to route into")
			for _, a := range mem.appends {
				assert.NotEqual(t, name, a.name, "nothing may be written into the holder's memory")
			}
			for i, subj := range nats.subjects {
				if strings.Contains(subj, "."+name+".") {
					assert.NotContains(t, string(nats.payloads[i]), "my private question",
						"the message must not be published to the holder's subjects (%s)", subj)
				}
			}
		})
	}
}

// Every session channelsd mints carries its creator mark for the conversation
// it was minted for, on the Create itself.
func TestFreshMint_StampsTheChannelsdMark(t *testing.T) {
	const key = "dm:U1"
	ctx := context.Background()
	ch := newChannel("c1")
	p, _, _, _, cli := newPipeline(t, ch)

	dec, err := p.Deliver(ctx, channelkinds.InboundEvent{
		Channel:     ch,
		ExternalIDs: channelkinds.ExternalIdentity{Kind: "fake", ExternalID: "U1", Email: "a@example.com"},
		ChannelKey:  key,
		MessageText: "hello",
	})
	require.NoError(t, err)
	require.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: dec.Session.Name}, &got))
	assert.True(t, spiceboxv1alpha1.MintedByChannelsdFor(&got, ch.Name, channelkey.LabelValue(key)),
		"a channelsd mint must be joinable by another replica's mint of the same conversation: annotations %v", got.Annotations)
}
