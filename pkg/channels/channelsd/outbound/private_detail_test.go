package outbound

import (
	"encoding/json"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

func TestPlacePrivateDetail(t *testing.T) {
	sess := channelevents.SessionRef{Namespace: "ns", Name: "s"}
	link := channelevents.InteractionScreenshotURL("https://webd.example", sess, "req-1")
	request := func(mutate func(*channelevents.InteractionRequestPayload)) channelevents.Envelope {
		p := channelevents.InteractionRequestPayload{
			AgentSessionRef: sess, Category: categories.PlanPhase, RequestRef: "req-1", Lead: "Approve?",
			Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
			ScreenshotURL: link,
		}
		if mutate != nil {
			mutate(&p)
		}
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		return channelevents.Envelope{Kind: channelevents.KindInteractionRequest, Payload: raw}
	}
	linkOf := func(env channelevents.Envelope) string {
		var p channelevents.InteractionRequestPayload
		require.NoError(t, json.Unmarshal(env.Payload, &p))
		return p.ScreenshotURL
	}

	t.Run("approver prompt: envelope passes unchanged, link kept", func(t *testing.T) {
		in := request(nil)
		out := placePrivateDetail(in, logr.Discard())
		assert.Equal(t, in, out)
		assert.Equal(t, link, linkOf(out))
	})
	t.Run("broadcast to participants: link removed before anything records or delivers it", func(t *testing.T) {
		out := placePrivateDetail(request(func(p *channelevents.InteractionRequestPayload) {
			p.Audience.Scope = channelevents.AudienceParticipants
		}), logr.Discard())
		assert.Empty(t, linkOf(out))
		assert.NotContains(t, string(out.Payload), "interaction-screenshot")
	})
	t.Run("notice: link removed", func(t *testing.T) {
		out := placePrivateDetail(request(func(p *channelevents.InteractionRequestPayload) {
			p.Category = categories.LoginCaptcha
		}), logr.Discard())
		assert.Empty(t, linkOf(out))
	})
	t.Run("another kind: untouched", func(t *testing.T) {
		in := channelevents.Envelope{Kind: channelevents.KindInteractionApplied, Payload: json.RawMessage(`{"x":1}`)}
		assert.Equal(t, in, placePrivateDetail(in, logr.Discard()))
	})
	t.Run("undecodable request: left for the sender to refuse", func(t *testing.T) {
		in := channelevents.Envelope{Kind: channelevents.KindInteractionRequest, Payload: json.RawMessage(`not json`)}
		assert.Equal(t, in, placePrivateDetail(in, logr.Discard()))
	})
}
