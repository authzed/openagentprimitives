package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

func TestIsStopMessage(t *testing.T) {
	defaults := spiceboxv1alpha1.DefaultStopPhrases
	cases := []struct {
		name    string
		text    string
		phrases []string
		self    string
		want    bool
	}{
		{"the word: stop", "stop", defaults, "", true},
		{"case and punctuation ignored: stop", "  Stop! ", defaults, "", true},
		{"leading self-mention ignored: stop", "<@UBOT> stop", defaults, "<@UBOT>", true},
		{"the emoji: stop", "🛑", defaults, "", true},
		{"the shortcode a chat surface sends for it: stop", ":octagonal_sign:", defaults, "", true},
		{"an instruction that starts with the word: not a stop", "stop the deploy", defaults, "", false},
		{"someone else's mention before the word: not a stop", "<@UOTHER> stop", defaults, "<@UBOT>", false},
		{"empty after the mention: not a stop", "<@UBOT>", defaults, "<@UBOT>", false},
		{"custom phrase: stop", "Halt.", []string{"halt"}, "", true},
		{"custom list replaces the defaults: not a stop", "stop", []string{"halt"}, "", false},
		{"empty list turns stopping off: not a stop", "stop", nil, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isStopMessage(tc.text, tc.phrases, tc.self))
		})
	}
}

// stopRequests returns the stop requests published, decoded.
func stopRequests(t *testing.T, rec *fakeNATS) []channelevents.StopRequestPayload {
	t.Helper()
	var out []channelevents.StopRequestPayload
	for i, subj := range rec.subjects {
		if !strings.HasSuffix(subj, ".in."+string(channelevents.KindStopRequest)) {
			continue
		}
		var env channelevents.Envelope
		require.NoError(t, json.Unmarshal(rec.payloads[i], &env))
		var pl channelevents.StopRequestPayload
		require.NoError(t, json.Unmarshal(env.Payload, &pl))
		out = append(out, pl)
	}
	return out
}

func TestDeliver_StopPhrase(t *testing.T) {
	withStop := func(phrases ...string) *spiceboxv1alpha1.AgentClass {
		ac := agentClass(t, metav1.ConditionTrue, spiceboxv1alpha1.ReasonAllReferencesResolve, "")
		ac.Spec.Stop = &spiceboxv1alpha1.StopConfig{Phrases: phrases}
		return ac
	}
	cases := []struct {
		name        string
		phase       string
		class       *spiceboxv1alpha1.AgentClass // nil keeps the fixture's default class
		text        string
		wantOutcome channelkinds.Outcome
		wantStop    bool
		wantAppend  bool
		wantAck     bool
		wantNotice  string
	}{
		{
			name:  "stop while working: recorded, runner asked to stop, no queued card",
			phase: spiceboxv1alpha1.AgentSessionPhaseRunning, text: "stop",
			wantOutcome: channelkinds.OutcomeRouted, wantStop: true, wantAppend: true,
		},
		{
			name:  "stop while blocked on an approval: runner asked to stop",
			phase: spiceboxv1alpha1.AgentSessionPhaseAwaitingDecision, text: "🛑",
			wantOutcome: channelkinds.OutcomeRouted, wantStop: true, wantAppend: true,
		},
		{
			name:  "stop with nothing running: told so, nothing recorded or woken",
			phase: spiceboxv1alpha1.AgentSessionPhaseIdle, text: "stop",
			wantOutcome: channelkinds.OutcomeHandledNoAgent, wantNotice: categories.NothingToStop,
		},
		{
			name:  "stop while the runner is still starting: delivered as an ordinary message, since a stop request would be lost",
			phase: spiceboxv1alpha1.AgentSessionPhasePending, text: "stop",
			wantOutcome: channelkinds.OutcomeRouted, wantAppend: true,
		},
		{
			name:  "stopping turned off for the class: an ordinary queued message",
			phase: spiceboxv1alpha1.AgentSessionPhaseRunning, class: withStop(), text: "stop",
			wantOutcome: channelkinds.OutcomeRouted, wantAppend: true, wantAck: true,
		},
		{
			name:  "custom phrase while working: runner asked to stop",
			phase: spiceboxv1alpha1.AgentSessionPhaseRunning, class: withStop("halt"), text: "halt",
			wantOutcome: channelkinds.OutcomeRouted, wantStop: true, wantAppend: true,
		},
		{
			name:  "an instruction that starts with the word: an ordinary queued message",
			phase: spiceboxv1alpha1.AgentSessionPhaseRunning, text: "stop the deploy and roll back",
			wantOutcome: channelkinds.OutcomeRouted, wantAppend: true, wantAck: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			existing := existingSession(t, "c1-abc", "", tc.phase)
			objs := []client.Object{ch, existing}
			if tc.class != nil {
				objs = append(objs, tc.class)
			}
			p, _, mem, nats, _ := newPipeline(t, objs...)

			dec, err := p.Deliver(context.Background(), channelkinds.InboundEvent{
				Channel:       ch,
				ExternalIDs:   channelkinds.ExternalIdentity{Kind: "slack", ExternalID: "U1", Email: "a@example.com"},
				ChannelKey:    "thread:C1:1",
				MessageText:   tc.text,
				SenderMention: "<@U1>",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutcome, dec.Outcome)

			if tc.wantAppend {
				assert.Len(t, mem.appends, 1, "the message is in the transcript for the next turn")
			} else {
				assert.Empty(t, mem.appends)
				assert.Empty(t, nats.subjects, "nothing is woken when there is nothing to stop")
			}

			stops := stopRequests(t, nats)
			if tc.wantStop {
				require.Len(t, stops, 1)
				assert.Equal(t, "<@U1>", stops[0].RequesterMention, "the notice names who stopped it")
				assert.Equal(t, "default/c1-abc", stops[0].SessionRef)
				assert.True(t, dec.Queued, "no kind announces a new turn for a stop")
			} else {
				assert.Empty(t, stops)
			}

			if tc.wantAck {
				assert.Len(t, queuedAckSubjects(t, nats), 1)
			} else {
				assert.Empty(t, queuedAckSubjects(t, nats), "a stop is not a message waiting its turn")
			}

			if tc.wantNotice != "" {
				require.NotNil(t, dec.Notice)
				assert.Equal(t, tc.wantNotice, dec.Notice.Category())
			}
		})
	}
}

func TestIsStopFor_OnlyAPersonCanStop(t *testing.T) {
	ch := newChannel("c1")
	existing := existingSession(t, "c1-abc", "", spiceboxv1alpha1.AgentSessionPhaseRunning)
	p, _, _, _, _ := newPipeline(t, ch, existing)
	human := channelkinds.InboundEvent{Channel: ch, MessageText: "stop"}
	fromAgent := human
	fromAgent.FromAgent = true

	assert.True(t, p.isStopFor(context.Background(), existing, human, false), "control: a person's stop is a stop")
	assert.False(t, p.isStopFor(context.Background(), existing, fromAgent, false), "another agent's message never stops a session")
	assert.False(t, p.isStopFor(context.Background(), existing, human, true), "nor does a non-human acting subject's")
}
