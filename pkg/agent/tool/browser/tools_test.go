package browser

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestWaitForClampsTimeout(t *testing.T) {
	cases := []struct {
		name        string
		seconds     int
		wantDur     time.Duration
		wantClamped bool
	}{
		{name: "huge value clamps to 30s", seconds: 3600, wantDur: 30 * time.Second, wantClamped: true},
		{name: "above-max clamps to 30s", seconds: 31, wantDur: 30 * time.Second, wantClamped: true},
		{name: "in-range passes through unclamped", seconds: 5, wantDur: 5 * time.Second, wantClamped: false},
		{name: "exactly max is not clamped", seconds: 30, wantDur: 30 * time.Second, wantClamped: false},
		{name: "exactly min is not clamped", seconds: 1, wantDur: 1 * time.Second, wantClamped: false},
		{name: "negative clamps up to 1s", seconds: -5, wantDur: 1 * time.Second, wantClamped: true},
		{name: "unset (0) defaults to 30s, not reported as clamped", seconds: 0, wantDur: 30 * time.Second, wantClamped: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, clamped := clampWaitTimeout(tc.seconds)
			assert.Equal(t, tc.wantDur, d)
			assert.Equal(t, tc.wantClamped, clamped)
			assert.LessOrEqual(t, d, 30*time.Second, "effective deadline must never exceed 30s")
		})
	}
}

func TestScreenshotOfferedOnlyWithImages(t *testing.T) {
	rt := spiceboxv1alpha1.ResolvedBrowserToolbox{
		Name: "demo",
		Ref:  "demo-browser",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access:      spiceboxv1alpha1.BrowserAccess{Mode: "blocklist"},
			Interaction: "readonly",
			State:       "ephemeral",
		},
	}

	hasScreenshot := func(acceptsImages bool) bool {
		tools, err := Synthesize(rt, "http://127.0.0.1:1", "tok", acceptsImages)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		for _, tl := range tools {
			if strings.HasSuffix(tl.Name(), "_screenshot") {
				return true
			}
		}
		return false
	}

	assert.False(t, hasScreenshot(false), "screenshot must be absent when the model does not accept images")
	assert.True(t, hasScreenshot(true), "screenshot must be offered when the model accepts images")
}

// TestInteractionActOffersSameSetInPhaseA proves the act/readonly branch offers
// the identical observation set in Phase A (acting tools arrive in Phase C).
func TestInteractionActOffersSameSetInPhaseA(t *testing.T) {
	base := spiceboxv1alpha1.ResolvedBrowserToolbox{
		Name: "demo",
		Ref:  "demo-browser",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{Mode: "blocklist"},
			State:  "ephemeral",
		},
	}
	readonly := base
	readonly.Spec.Interaction = "readonly"
	act := base
	act.Spec.Interaction = "act"

	ro, err := Synthesize(readonly, "http://127.0.0.1:1", "tok", true)
	assert.NoError(t, err)
	ac, err := Synthesize(act, "http://127.0.0.1:1", "tok", true)
	assert.NoError(t, err)
	assert.Equal(t, toolNames(ro), toolNames(ac), "act and readonly offer the same set in Phase A")
}

// A gate Chrome cannot connect to has refused nothing. Reporting that as a
// policy denial names a rule that never fired, so the two must classify apart.
func TestNavigationErrorClassification(t *testing.T) {
	cases := []struct {
		name            string
		errText         string
		wantDenial      bool
		wantUnreachable bool
	}{
		{name: "gate refused the CONNECT: a denial", errText: "net::ERR_TUNNEL_CONNECTION_FAILED", wantDenial: true},
		{name: "gate could not be reached: unreachable, not a denial", errText: "net::ERR_PROXY_CONNECTION_FAILED", wantUnreachable: true},
		{name: "other proxy error: a denial", errText: "net::ERR_PROXY_AUTH_UNSUPPORTED", wantDenial: true},
		{name: "ordinary load failure: neither", errText: "net::ERR_NAME_NOT_RESOLVED"},
		{name: "no error: neither", errText: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantDenial, isProxyDenial(tc.errText), "isProxyDenial")
			assert.Equal(t, tc.wantUnreachable, isProxyUnreachable(tc.errText), "isProxyUnreachable")
		})
	}
}

// TestBrowserToolsAreAlwaysUntrustedSources: every browser tool reports its
// result as untrusted public content, which is what the runner's read gate
// stamps onto the result's provenance tag.
func TestBrowserToolsAreAlwaysUntrustedSources(t *testing.T) {
	tools, err := Synthesize(spiceboxv1alpha1.ResolvedBrowserToolbox{Name: "web", Ref: "web"}, "http://127.0.0.1:1", "tok", true)
	require.NoError(t, err)
	require.NotEmpty(t, tools)
	for _, tl := range tools {
		u, ok := tl.(agenttool.UntrustedSourceTool)
		require.True(t, ok, "%s must implement UntrustedSourceTool", tl.Name())
		assert.True(t, u.UntrustedSource(), "%s", tl.Name())
	}
}
