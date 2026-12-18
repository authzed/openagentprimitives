package interactionscreenshot_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/standing"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/web/webui"
	"github.com/authzed/openagentprimitives/pkg/web/webui/interactionscreenshot"
)

const (
	trustedHost = "webd.example"
	sandboxHost = "sandbox.example"
	approver    = "user:approver@example.com"
	participant = "user:participant@example.com"
	stranger    = "user:stranger@example.com"
	reqRef      = "req-shot-1"
	// pngBytes is distinctive so a test can tell the image was served.
	pngBytes = "\x89PNG\r\n\x1a\nDISTINCTIVE-SCREENSHOT-BYTES"
)

var sess = channelevents.SessionRef{Namespace: "ns", Name: "s"}

// fakeChecks answers standing.Checks from fixed sets: approvers hold
// agentsession#approve, participants hold #interact.
type fakeChecks struct {
	approvers, participants map[string]bool
	err                     error
}

func (f fakeChecks) CheckApproverAuthorized(_ context.Context, _ authz.SessionRef, _ []authz.ApproverResourceRef, id identity.CanonicalUserID) (bool, error) {
	return f.approvers[id.String()], f.err
}

func (f fakeChecks) CheckSessionInteract(_ context.Context, _ authz.SessionRef, id identity.CanonicalUserID, _ bool) (bool, error) {
	return f.participants[id.String()] || f.approvers[id.String()], f.err
}

func (f fakeChecks) CheckOnResource(context.Context, string, string, string, identity.CanonicalUserID, bool) (bool, error) {
	return false, f.err
}

// fakeDeps answers the route from an in-memory record and screenshot, and
// asks the SHARED standing.Decider over fakeChecks, as webd does over SpiceDB.
type fakeDeps struct {
	req        *interactionscreenshot.Request
	reqErr     error
	checks     fakeChecks
	screenshot []byte
}

func (f *fakeDeps) Request(_ context.Context, s channelevents.SessionRef, ref string) (interactionscreenshot.Request, bool, error) {
	if f.reqErr != nil {
		return interactionscreenshot.Request{}, false, f.reqErr
	}
	if f.req == nil || s != f.req.Payload.AgentSessionRef || ref != f.req.Payload.RequestRef {
		return interactionscreenshot.Request{}, false, nil
	}
	return *f.req, true, nil
}

func (f *fakeDeps) Standing(ctx context.Context, s channelevents.SessionRef, req interactionscreenshot.Request, subject string) (string, error) {
	cat, ok := channelinteractions.Get(req.Payload.Category)
	if !ok {
		return "", errors.New("unknown category")
	}
	id, err := identity.Subject(subject).CanonicalUserID()
	if err != nil {
		return "", err
	}
	pl := req.Payload
	return standing.Decider(ctx, f.checks, standing.Question{
		Session: authz.SessionRef{Namespace: s.Namespace, Name: s.Name}, RequestRef: pl.RequestRef,
		Category: cat, Request: &pl, Decider: id,
	})
}

func (f *fakeDeps) Screenshot(_ context.Context, s channelevents.SessionRef, ref string) ([]byte, bool, error) {
	if f.screenshot == nil || s != sess || ref != reqRef {
		return nil, false, nil
	}
	return f.screenshot, true, nil
}

func (f *fakeDeps) Logger() logr.Logger { return logr.Discard() }

func link(t *testing.T) string {
	t.Helper()
	l := channelevents.InteractionScreenshotURL("https://"+trustedHost, sess, reqRef)
	require.NotEmpty(t, l)
	return l
}

func planPhaseRequest(t *testing.T) *interactionscreenshot.Request {
	t.Helper()
	return &interactionscreenshot.Request{Payload: channelevents.InteractionRequestPayload{
		AgentSessionRef: sess,
		Category:        categories.PlanPhase,
		RequestRef:      reqRef,
		Lead:            "Approve acting on example.com",
		Audience:        channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
		ScreenshotURL:   link(t),
	}}
}

func baseDeps(t *testing.T) *fakeDeps {
	t.Helper()
	return &fakeDeps{
		req: planPhaseRequest(t),
		checks: fakeChecks{
			approvers:    map[string]bool{"approver@example.com": true},
			participants: map[string]bool{"participant@example.com": true},
		},
		screenshot: []byte(pngBytes),
	}
}

// newServer mounts the component behind the real webui framework. The
// authenticator reads a test header; no header means not signed in.
func newServer(t *testing.T, d interactionscreenshot.Deps) *webui.Server {
	t.Helper()
	authenticate := func(r *http.Request) (string, bool) {
		s := r.Header.Get("X-Test-Subject")
		return s, s != ""
	}
	beginLogin := func(*http.Request) (string, bool) { return "https://" + trustedHost + "/login", true }
	s, err := webui.NewServer(authenticate, beginLogin,
		func() string { return trustedHost }, func() string { return sandboxHost },
		nil, d, []webui.WebUI{interactionscreenshot.UI{}})
	require.NoError(t, err)
	return s
}

type response struct {
	status int
	header http.Header
	body   string
}

func fetch(t *testing.T, s *webui.Server, method, rawURL, subject, userAgent string) response {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	r := httptest.NewRequest(method, "http://"+trustedHost+u.RequestURI(), nil)
	if subject != "" {
		r.Header.Set("X-Test-Subject", subject)
	}
	if userAgent != "" {
		r.Header.Set("User-Agent", userAgent)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	body, err := io.ReadAll(w.Result().Body)
	require.NoError(t, err)
	h := w.Result().Header.Clone()
	h.Del("Date")
	return response{status: w.Code, header: h, body: string(body)}
}

// notFound is the response for a request nobody ever raised: the baseline
// every refusal must equal exactly.
func notFound(t *testing.T) response {
	t.Helper()
	other := channelevents.InteractionScreenshotURL("https://"+trustedHost, sess, "req-that-never-existed")
	return fetch(t, newServer(t, baseDeps(t)), http.MethodGet, other, approver, "")
}

func TestInteractionScreenshot_EveryRefusalIsIndistinguishableFromNotFound(t *testing.T) {
	baseline := notFound(t)
	require.Equal(t, http.StatusNotFound, baseline.status)
	assert.NotContains(t, baseline.body, "DISTINCTIVE")

	cases := []struct {
		name      string
		mutate    func(*fakeDeps)
		subject   string
		userAgent string
		rawURL    func(t *testing.T) string
	}{
		{name: "participant who cannot decide the request: not found", subject: participant},
		{name: "signed-in person with no part in the session: not found", subject: stranger},
		{name: "not signed in: not found, never a sign-in redirect"},
		{name: "chat client link preview (anonymous unfurl): not found", userAgent: "Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)"},
		{name: "standing check errors: not found, fail closed", subject: approver,
			mutate: func(d *fakeDeps) { d.checks.err = errors.New("spicedb unavailable") }},
		{name: "request record unreadable: not found", subject: approver,
			mutate: func(d *fakeDeps) { d.reqErr = errors.New("memory unavailable") }},
		{name: "request record gone (session collected): not found", subject: approver,
			mutate: func(d *fakeDeps) { d.req = nil }},
		{name: "request raised with no screenshot: not found", subject: approver,
			mutate: func(d *fakeDeps) { d.req.Payload.ScreenshotURL = "" }},
		{name: "request broadcast to every participant may show none: not found", subject: approver,
			mutate: func(d *fakeDeps) { d.req.Payload.Audience.Scope = channelevents.AudienceParticipants }},
		{name: "notice category has no deciders and may show none: not found", subject: approver,
			mutate: func(d *fakeDeps) { d.req.Payload.Category = categories.LoginCaptcha }},
		{name: "screenshot render gone: not found", subject: approver,
			mutate: func(d *fakeDeps) { d.screenshot = nil }},
		{name: "resolved request, person who could not decide it: not found", subject: participant,
			mutate: func(d *fakeDeps) { d.req.Resolved = true }},
		{name: "malformed link: not found", subject: approver,
			rawURL: func(*testing.T) string {
				return "https://" + trustedHost + channelevents.InteractionScreenshotPath + "?request=" + reqRef
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := baseDeps(t)
			if tc.mutate != nil {
				tc.mutate(d)
			}
			u := link(t)
			if tc.rawURL != nil {
				u = tc.rawURL(t)
			}
			got := fetch(t, newServer(t, d), http.MethodGet, u, tc.subject, tc.userAgent)
			assert.Equal(t, baseline, got, "a refusal must be byte-for-byte the not-found response")
		})
	}
}

func TestInteractionScreenshot_ApproverGetsTheImage_PrivatelyAndUncached(t *testing.T) {
	for _, resolved := range []bool{false, true} {
		name := "pending request: approver gets the image"
		if resolved {
			name = "resolved request, still retained: approver may still look at what they decided"
		}
		t.Run(name, func(t *testing.T) {
			d := baseDeps(t)
			d.req.Resolved = resolved
			got := fetch(t, newServer(t, d), http.MethodGet, link(t), approver, "")
			require.Equal(t, http.StatusOK, got.status)
			assert.Equal(t, pngBytes, got.body)
			assert.Equal(t, "image/png", got.header.Get("Content-Type"))
			assert.Contains(t, got.header.Get("Cache-Control"), "no-store")
			assert.Contains(t, got.header.Get("Cache-Control"), "private")
			assert.Equal(t, "no-referrer", got.header.Get("Referrer-Policy"))
			assert.Equal(t, "nosniff", got.header.Get("X-Content-Type-Options"))
			assert.Contains(t, got.header.Get("Vary"), "Cookie")
		})
	}
}

func TestInteractionScreenshot_HeadRevealsNothingMore(t *testing.T) {
	d := baseDeps(t)
	anon := fetch(t, newServer(t, d), http.MethodHead, link(t), "", "")
	missing := fetch(t, newServer(t, d), http.MethodHead,
		channelevents.InteractionScreenshotURL("https://"+trustedHost, sess, "req-that-never-existed"), approver, "")
	assert.Equal(t, missing, anon, "HEAD refusals must match too, including Content-Length")
	assert.Equal(t, http.StatusNotFound, anon.status)
}

func TestInteractionScreenshot_NoRouteWithoutDeps(t *testing.T) {
	assert.Empty(t, interactionscreenshot.UI{}.Routes(struct{}{}),
		"a webd without the viewer's dependencies serves no screenshot route at all")
}
