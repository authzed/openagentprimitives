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
		out := placePrivateDetail(in, func() string { return "https://webd.example" }, logr.Discard())
		assert.Equal(t, in, out)
		assert.Equal(t, link, linkOf(out))
	})
	t.Run("broadcast to participants: link removed before anything records or delivers it", func(t *testing.T) {
		out := placePrivateDetail(request(func(p *channelevents.InteractionRequestPayload) {
			p.Audience.Scope = channelevents.AudienceParticipants
		}), func() string { return "https://webd.example" }, logr.Discard())
		assert.Empty(t, linkOf(out))
		assert.NotContains(t, string(out.Payload), "interaction-screenshot")
	})
	t.Run("notice: link removed", func(t *testing.T) {
		out := placePrivateDetail(request(func(p *channelevents.InteractionRequestPayload) {
			p.Category = categories.LoginCaptcha
		}), func() string { return "https://webd.example" }, logr.Discard())
		assert.Empty(t, linkOf(out))
	})
	t.Run("another kind: untouched", func(t *testing.T) {
		in := channelevents.Envelope{Kind: channelevents.KindInteractionApplied, Payload: json.RawMessage(`{"x":1}`)}
		assert.Equal(t, in, placePrivateDetail(in, func() string { return "https://webd.example" }, logr.Discard()))
	})
	t.Run("undecodable request: left for the sender to refuse", func(t *testing.T) {
		in := channelevents.Envelope{Kind: channelevents.KindInteractionRequest, Payload: json.RawMessage(`not json`)}
		assert.Equal(t, in, placePrivateDetail(in, func() string { return "https://webd.example" }, logr.Discard()))
	})
}

// TestPlacePrivateDetail_LinkMustBeOnWebd: a link that names the right request
// but points at any host other than webd's own is removed, as is every link
// when webd's address is unknown.
func TestPlacePrivateDetail_LinkMustBeOnWebd(t *testing.T) {
	sess := channelevents.SessionRef{Namespace: "ns", Name: "s"}
	env := func(base string) channelevents.Envelope {
		p := channelevents.InteractionRequestPayload{
			AgentSessionRef: sess, Category: categories.PlanPhase, RequestRef: "req-1", Lead: "Approve?",
			Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
			ScreenshotURL: channelevents.InteractionScreenshotURL(base, sess, "req-1"),
		}
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		return channelevents.Envelope{Kind: channelevents.KindInteractionRequest, Payload: raw}
	}
	linkOf := func(e channelevents.Envelope) string {
		var p channelevents.InteractionRequestPayload
		require.NoError(t, json.Unmarshal(e.Payload, &p))
		return p.ScreenshotURL
	}
	webd := func() string { return "https://webd.example" }

	assert.NotEmpty(t, linkOf(placePrivateDetail(env("https://webd.example"), webd, logr.Discard())), "webd's own link is kept")
	assert.Empty(t, linkOf(placePrivateDetail(env("https://evil.example"), webd, logr.Discard())), "another host is removed")
	assert.Empty(t, linkOf(placePrivateDetail(env("http://webd.example"), webd, logr.Discard())), "another scheme is removed")
	assert.Empty(t, linkOf(placePrivateDetail(env("https://webd.example"), nil, logr.Discard())), "no known webd: removed")
	assert.Empty(t, linkOf(placePrivateDetail(env("https://webd.example"), func() string { return "" }, logr.Discard())), "empty webd address: removed")
}
