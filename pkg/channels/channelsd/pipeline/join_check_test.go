package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkey"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// A fresh mint is named deterministically from (channel, key), so its Create
// can meet a session already under that name. channelsd joins it only when it
// provably minted it for this same conversation: its channel labels AND its
// creator mark, which only channelsd and the operator may write. A holder
// without this conversation's labels is passed over for a fallback name; one
// carrying them without the mark is refused. Either way the holder gets
// neither the message nor started_by.
const holderUID = types.UID("0f6c1d2e-5b7a-4c3d-9e8f-123456789abc")

// assertNothingReachedHolder checks that neither the holder's memory nor its
// NATS subjects received anything of the person's message.
func assertNothingReachedHolder(t *testing.T, mem *fakeMemory, nats *fakeNATS, holder string) {
	t.Helper()
	for _, a := range mem.appends {
		assert.NotEqual(t, holder, a.name, "nothing may be written into the holder's memory")
	}
	for i, subj := range nats.subjects {
		if strings.Contains(subj, "."+holder+".") {
			assert.NotContains(t, string(nats.payloads[i]), "my private question",
				"the message must not be published to the holder's subjects (%s)", subj)
		}
	}
}

func deliverFresh(t *testing.T, p *Pipeline, ch *spiceboxv1alpha1.Channel, key, text string) channelkinds.InboundDecision {
	t.Helper()
	dec, err := p.Deliver(context.Background(), channelkinds.InboundEvent{
		Channel:     ch,
		ExternalIDs: channelkinds.ExternalIdentity{Kind: "fake", ExternalID: "U1", Email: "a@example.com"},
		ChannelKey:  key,
		MessageText: text,
	})
	require.NoError(t, err)
	return dec
}

func labellessHolder(name, ns string, uid types.UID) *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: uid},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			Class:  "ac1",
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "the holder's own prompt"},
		},
	}
}

// A session holding the conversation's name without its labels does not block
// the conversation: the session is minted under the fallback name, the next
// message reaches it by label, and nothing is written to the holder.
func TestFreshMint_LabellessHolderIsPassedOverForTheFallback(t *testing.T) {
	const key = "dm:U1"
	ctx := context.Background()
	ch := newChannel("c1")
	name := makeSessionName(ch, key)
	held := labellessHolder(name, ch.Namespace, holderUID)
	p, _, mem, nats, cli := newPipeline(t, ch, held)

	var before spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: name}, &before))

	first := deliverFresh(t, p, ch, key, "my private question")
	require.Equal(t, channelkinds.OutcomeRouted, first.Outcome)
	fallback := fallbackSessionBase(ch, key, holderUID)
	assert.Equal(t, fallback, first.Session.Name)
	assert.NotEqual(t, name, fallback)
	assert.LessOrEqual(t, len(fallback)+len("-g512"), spiceboxv1alpha1.AgentSessionNameMaxLength)

	var minted spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: fallback}, &minted))
	assert.True(t, spiceboxv1alpha1.MintedByChannelsdFor(&minted, ch.Name, channelkey.LabelValue(key)),
		"the fallback session is an ordinary channelsd mint of this conversation")
	assert.Equal(t, "my private question", minted.Spec.Prompt.Inline)

	second := deliverFresh(t, p, ch, key, "my private follow-up")
	require.Equal(t, channelkinds.OutcomeRouted, second.Outcome)
	assert.Equal(t, fallback, second.Session.Name, "the follow-up reaches the fallback session")

	var list spiceboxv1alpha1.AgentSessionList
	require.NoError(t, cli.List(ctx, &list))
	assert.Len(t, list.Items, 2, "the holder and the one fallback session, nothing else")

	var after spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: name}, &after))
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion, "nothing is written to the holder")
	assertNothingReachedHolder(t, mem, nats, name)
	for _, a := range mem.appends {
		assert.NotEqual(t, name, a.name)
	}
}

// Two replicas that both find the name held compute the same fallback, so the
// one whose Create loses joins the other's session there.
func TestFreshMint_ReplicasConvergeOnTheFallback(t *testing.T) {
	const key = "dm:U1"
	ch := newChannel("c1")
	name := makeSessionName(ch, key)
	fallback := fallbackSessionBase(ch, key, holderUID)
	keyLabel := channelkey.LabelValue(key)
	replicas := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name: fallback, Namespace: ch.Namespace, UID: "replica-mint",
			Labels: map[string]string{
				spiceboxv1alpha1.LabelChannelName: ch.Name,
				spiceboxv1alpha1.LabelChannelKey:  keyLabel,
			},
			Annotations: map[string]string{
				spiceboxv1alpha1.AnnotationChannelsdMintedFor: spiceboxv1alpha1.ChannelsdMintMarkFor(ch.Name, keyLabel),
			},
		},
		Spec: spiceboxv1alpha1.AgentSessionSpec{Class: "ac1", Prompt: spiceboxv1alpha1.PromptSource{Inline: "the other replica's mint"}},
	}
	p, _, _, _, cli := newPipeline(t, ch, labellessHolder(name, ch.Namespace, holderUID), replicas)
	// The other replica's session landed after this replica's correlation List.
	p.K8s = hiddenFromCorrelation(cli, fallback)

	dec := deliverFresh(t, p, ch, key, "my private question")
	require.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)
	assert.Equal(t, fallback, dec.Session.Name, "joins the other replica's fallback mint")

	var list spiceboxv1alpha1.AgentSessionList
	require.NoError(t, cli.List(context.Background(), &list))
	assert.Len(t, list.Items, 2, "no second fallback session")
}

// When the fallback name is itself held by a session not minted for this
// conversation, the message is refused rather than walking on to another
// fallback.
func TestFreshMint_HeldFallbackIsRefused(t *testing.T) {
	const key = "dm:U1"
	ctx := context.Background()
	ch := newChannel("c1")
	name := makeSessionName(ch, key)
	fallback := fallbackSessionBase(ch, key, holderUID)
	p, az, mem, nats, cli := newPipeline(t, ch,
		labellessHolder(name, ch.Namespace, holderUID),
		labellessHolder(fallback, ch.Namespace, "second-squat"))

	dec := deliverFresh(t, p, ch, key, "my private question")
	assert.Equal(t, channelkinds.OutcomeRefused, dec.Outcome)
	require.NotNil(t, dec.Notice, "a refused message must be surfaced to the person")
	assert.Equal(t, categories.SessionNameHeld, dec.Notice.Category())
	assert.Zero(t, az.startedByCalls)
	assert.Empty(t, dec.Session.Name)
	assertNothingReachedHolder(t, mem, nats, name)
	assertNothingReachedHolder(t, mem, nats, fallback)

	var list spiceboxv1alpha1.AgentSessionList
	require.NoError(t, cli.List(ctx, &list))
	assert.Len(t, list.Items, 2, "no session is minted")
	for _, s := range list.Items {
		assert.Equal(t, "the holder's own prompt", s.Spec.Prompt.Inline)
	}
}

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
		// wantFallback: the holder is passed over and the conversation's
		// session is minted under fallbackSessionBase instead.
		wantFallback bool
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
			name:         "a session someone made under the name, no labels and no mark: minted under the fallback",
			wantFallback: true,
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
			name:         "marked for this conversation but labelled for another: minted under the fallback",
			wantFallback: true,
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
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ch.Namespace, UID: holderUID},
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
			assertNothingReachedHolder(t, mem, nats, name)

			if tc.wantFallback {
				assert.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)
				assert.Equal(t, fallbackSessionBase(ch, key, holderUID), dec.Session.Name, "minted under the fallback name")
				assert.Equal(t, 1, az.startedByCalls, "the person is the starter of the fallback session")
				return
			}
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
