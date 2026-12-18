package channelinteractions_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

// withRealCategories registers the shipped categories for one test. Other
// tests in this package Reset the registry and leave it empty.
func withRealCategories(t *testing.T) {
	t.Helper()
	channelinteractions.Reset()
	categories.RegisterAll()
	t.Cleanup(channelinteractions.Reset)
}

func TestPrivateScreenshotLink_PlacedByCategoryProperties(t *testing.T) {
	withRealCategories(t)
	sess := channelevents.SessionRef{Namespace: "ns", Name: "s"}
	link := channelevents.InteractionScreenshotURL("https://webd.example", sess, "req-1")
	base := func() channelevents.InteractionRequestPayload {
		return channelevents.InteractionRequestPayload{
			AgentSessionRef: sess, Category: categories.PlanPhase, RequestRef: "req-1",
			Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
			ScreenshotURL: link,
		}
	}
	cases := []struct {
		name   string
		mutate func(*channelevents.InteractionRequestPayload)
		want   string
	}{
		{name: "approver prompt on a private surface: link kept", want: link},
		{name: "requester prompt (login_human_step): link kept",
			mutate: func(p *channelevents.InteractionRequestPayload) {
				p.Category = categories.LoginHumanStep
				p.Audience.Scope = channelevents.AudienceRequester
			}, want: link},
		{name: "notice (no deciders): no link",
			mutate: func(p *channelevents.InteractionRequestPayload) { p.Category = categories.LoginCaptcha }},
		{name: "broadcast to every participant: no link",
			mutate: func(p *channelevents.InteractionRequestPayload) {
				p.Audience.Scope = channelevents.AudienceParticipants
			}},
		{name: "unknown category: no link",
			mutate: func(p *channelevents.InteractionRequestPayload) { p.Category = "no_such_category" }},
		{name: "link naming another request: no link",
			mutate: func(p *channelevents.InteractionRequestPayload) { p.RequestRef = "req-2" }},
		{name: "link naming another session: no link",
			mutate: func(p *channelevents.InteractionRequestPayload) { p.AgentSessionRef.Name = "other" }},
		{name: "any other URL: no link",
			mutate: func(p *channelevents.InteractionRequestPayload) {
				p.ScreenshotURL = "https://evil.example/x?request=req-1"
			}},
		{name: "none set: none",
			mutate: func(p *channelevents.InteractionRequestPayload) { p.ScreenshotURL = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base()
			if tc.mutate != nil {
				tc.mutate(&p)
			}
			assert.Equal(t, tc.want, channelinteractions.PrivateScreenshotLink(p))
		})
	}
}

func TestSurfaceType_Private(t *testing.T) {
	assert.True(t, channelinteractions.SurfaceEphemeralDMFallback.Private())
	assert.True(t, channelinteractions.SurfaceDMOnly.Private())
	assert.False(t, channelinteractions.SurfaceType("posted_in_channel").Private(),
		"a surface nobody declared private is not")
}

func TestRenderText_CarriesTheLinkOnlyWherePlaced(t *testing.T) {
	withRealCategories(t)
	sess := channelevents.SessionRef{Namespace: "ns", Name: "s"}
	link := channelevents.InteractionScreenshotURL("https://webd.example", sess, "req-1")
	p := channelevents.InteractionRequestPayload{
		AgentSessionRef: sess, Category: categories.PlanPhase, RequestRef: "req-1", Lead: "Approve?",
		Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
		ScreenshotURL: link,
	}
	assert.Contains(t, channelinteractions.RenderText(p, nil), link)
	p.Audience.Scope = channelevents.AudienceParticipants
	assert.NotContains(t, channelinteractions.RenderText(p, nil), link)
}
