//go:build e2e

// Package scheduled_session_view_test proves a schedule needs no Slack: with a
// role=output browser Channel, the run's reply and any approval it waits on are
// both durable, so whoever opens the session later finds them.
package scheduled_session_view_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/bento"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/browser"
	"github.com/authzed/openagentprimitives/pkg/channels/channelsd/pipeline"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/web/webui/livemirror"
	"github.com/authzed/openagentprimitives/test/e2e"
)

const (
	ownerID    = "b3duZXJAZXhhbXBsZS5jb20" // owner@example.com, as the manifest's spec.owner.explicit
	digestText = "Three pull requests merged this week."
	channelKey = "cron:demo-digest-cron:1"
)

// scheduleSink is channelsd's bentoInboundSink for this scenario: it carries a
// real bento firing into the real inbound pipeline.
type scheduleSink struct {
	k8s  client.Client
	pipe channelkinds.InboundPipeline
}

func (s scheduleSink) Handle(ctx context.Context, m bento.InboundMessage) error {
	var ch spiceboxv1alpha1.Channel
	if err := s.k8s.Get(ctx, client.ObjectKey{Namespace: m.ChannelNamespace, Name: m.ChannelName}, &ch); err != nil {
		return err
	}
	_, err := s.pipe.Deliver(ctx, channelkinds.InboundEvent{
		Channel: &ch, ChannelKey: channelKey, MessageText: m.Body, AuthzSubject: m.AuthzSubject,
	})
	return err
}

func TestScheduledSessionIsReadInTheSessionView(t *testing.T) {
	manifests, err := os.ReadFile("manifests.yaml")
	require.NoError(t, err)
	t.Cleanup(func() { bento.SetInboundSink(nil) })

	h := e2e.Start(t, e2e.Options{
		ExtraManifests: []string{string(manifests)},
		DefaultTimeout: 30 * time.Second,
		// What the session view reads a reply by.
		RecordDeliveredReplies: true,
		PipelineExtender: func(pl *pipeline.Pipeline, v e2e.ExtenderView) {
			bento.SetInboundSink(scheduleSink{k8s: v.K8s, pipe: pl})
		},
	})
	h.LLM.OnUserMessage("run the digest").Reply(e2e.RespondToUser(digestText))
	h.LLM.OnToolResult("respond_to_user", e2e.AnyResult()).Reply(e2e.EndTurn()).Repeating()

	h.WaitForAgentClassValid("demo-digest", 30*time.Second)
	for _, name := range []string{"demo-digest-view", "demo-digest-cron"} {
		waitForChannelValid(t, h, name)
	}

	startSchedule(t, h, "demo-digest-cron")
	sess := h.EventuallySessions(t, channelKey, 1, 60*time.Second)[0]
	require.NotNil(t, sess.Spec.OutputChannel)
	assert.Equal(t, browser.KindName, sess.Spec.OutputChannel.Kind)
	assert.Empty(t, sess.Annotations[spiceboxv1alpha1.AnnotationStartedByCanonicalID], "nobody started this run")
	assert.NotContains(t, sess.Annotations, spiceboxv1alpha1.AnnotationSessionOpening)

	t.Run("the prompt and the reply are in what the session view reads", func(t *testing.T) {
		// webd's own read path: the operator's memory API over HTTP, with
		// webd's read-only token. Nobody was connected while the run happened.
		const webdToken = "webd-token"
		reg := tokens.NewRegistry()
		reg.SetWebdToken(webdToken)
		srv := httptest.NewServer(httpsrv.NewHandler(h.Memory(), reg))
		t.Cleanup(srv.Close)

		var texts []string
		e2e.Eventually(t, 60*time.Second, func() bool {
			hist, err := livemirror.ReadHistory(t.Context(), srv.URL, webdToken, sess.Namespace, sess.Name, logr.Discard())
			if err != nil {
				t.Logf("read history: %v", err)
				return false
			}
			texts = nil
			for _, e := range hist.Timeline {
				texts = append(texts, e.Text)
			}
			return len(texts) >= 2
		}, "the run's reply never reached the durable history")
		assert.Equal(t, []string{"run the digest", digestText}, texts)
	})

	t.Run("the declared owner, and nobody else, may open and answer it", func(t *testing.T) {
		e2e.Eventually(t, 30*time.Second, func() bool {
			ok, err := h.SpiceDB.CheckInteract(t.Context(), sess.Namespace, sess.Name, identity.CanonicalFromTrusted(ownerID, "e2e fixture"), true)
			return err == nil && ok
		}, "the explicit owner must hold interact")
		ok, err := h.SpiceDB.CheckInteract(t.Context(), sess.Namespace, sess.Name, identity.CanonicalFromTrusted("c3RyYW5nZXI", "e2e fixture"), true)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("an approval raised with nobody connected is shown to whoever opens the view", func(t *testing.T) {
		out := channelevents.SubjectOut(channelevents.SubjectPrefix(sess.Namespace, sess.Name), channelevents.KindInteractionRequest)
		sub, err := h.NATS().SubscribeSync(out)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })

		publish(t, h, &sess, channelevents.KindInteractionRequest, channelevents.InteractionRequestPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: sess.Namespace, Name: sess.Name},
			Category:        categories.PlanPhase,
			RequestRef:      "phase-1",
			Lead:            "Approve this phase?",
			Audience: channelevents.InteractionAudience{
				Scope:     channelevents.AudienceApprovers,
				Approvers: []channelevents.ExternalIdentity{{Kind: browser.KindName, Subject: identity.Subject("user:" + ownerID)}},
			},
			Actions: []channelevents.InteractionAction{
				{ID: "approve", Label: "Approve", Kind: channelevents.ActionKindDecision},
				{ID: "deny", Label: "Deny", Kind: channelevents.ActionKindDecision},
			},
		})
		assert.Equal(t, "phase-1", nextRequestRef(t, sub), "the live prompt, which nobody was there to see")

		// The view attaching later asks for whatever the session waits on. The
		// relay records the prompt on its own goroutine, so ask until it has.
		e2e.Eventually(t, 30*time.Second, func() bool {
			publish(t, h, &sess, channelevents.KindResurfaceRequest, channelevents.ResurfaceRequestPayload{})
			msg, err := sub.NextMsg(time.Second)
			return err == nil && requestRef(t, msg.Data) == "phase-1"
		}, "a view opened later must be shown the outstanding approval")
	})
}

// startSchedule runs the Channel's real bento stream. The harness starts every
// Channel's listener but does not reconcile one, which is where channelsd hands
// bento its schedule.
func startSchedule(t *testing.T, h *e2e.Harness, name string) {
	t.Helper()
	var ch spiceboxv1alpha1.Channel
	require.NoError(t, h.K8s.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, &ch))
	l := bento.Kind{}.NewListener(channelkinds.Deps{Channel: &ch})
	r, ok := l.(interface {
		Reconcile(context.Context, *spiceboxv1alpha1.Channel) error
	})
	require.True(t, ok, "the bento listener must be reconcilable")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, l.Stop(context.Background()))
	})
	require.NoError(t, r.Reconcile(ctx, &ch))
}

func waitForChannelValid(t *testing.T, h *e2e.Harness, name string) {
	t.Helper()
	var last string
	e2e.Eventually(t, 30*time.Second, func() bool {
		var ch spiceboxv1alpha1.Channel
		if err := h.K8s.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, &ch); err != nil {
			last = err.Error()
			return false
		}
		cond := meta.FindStatusCondition(ch.Status.Conditions, spiceboxv1alpha1.ChannelConditionValid)
		if cond == nil {
			return false
		}
		if msg := cond.Reason + ": " + cond.Message; msg != last {
			last = msg
			t.Logf("Channel %s Valid=%s %s", name, cond.Status, msg)
		}
		return cond.Status == "True"
	}, "Channel "+name+" never became Valid")
}

func publish(t *testing.T, h *e2e.Harness, sess *spiceboxv1alpha1.AgentSession, kind channelevents.Kind, payload any) {
	t.Helper()
	env, err := channelevents.BuildEnvelope(sess.Namespace, sess.Name, kind, payload)
	require.NoError(t, err)
	b, err := json.Marshal(env)
	require.NoError(t, err)
	require.NoError(t, h.NATS().Publish(channelevents.SubjectIn(channelevents.SubjectPrefix(sess.Namespace, sess.Name), kind), b))
}

func requestRef(t *testing.T, data []byte) string {
	t.Helper()
	var env channelevents.Envelope
	require.NoError(t, json.Unmarshal(data, &env))
	var pl channelevents.InteractionRequestPayload
	require.NoError(t, json.Unmarshal(env.Payload, &pl))
	return pl.RequestRef
}

func nextRequestRef(t *testing.T, sub *nats.Subscription) string {
	t.Helper()
	msg, err := sub.NextMsg(10 * time.Second)
	require.NoError(t, err)
	return requestRef(t, msg.Data)
}
