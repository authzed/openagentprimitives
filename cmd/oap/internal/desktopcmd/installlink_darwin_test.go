//go:build darwin && arm64

package desktopcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/linkinstall"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/links"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/settingsui"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/install"
)

const testLinkRef = "ghcr.io/acme/agents/demo-agent:1.0"

func testInstallLink(ref string) string { return "oap://install/agent?v=1&ref=" + ref }

// captureLinkNotify swaps linkNotify for a recorder for the test's duration.
func captureLinkNotify(t *testing.T) *[]string {
	t.Helper()
	var got []string
	orig := linkNotify
	linkNotify = func(msg string) { got = append(got, msg) }
	t.Cleanup(func() { linkNotify = orig })
	return &got
}

// stubPrepareLink swaps prepareLink for fn and counts its calls.
func stubPrepareLink(t *testing.T, fn func(ctx context.Context, supportDir, ref string) ([]byte, linkinstall.Prompt, error)) *int {
	t.Helper()
	calls := 0
	orig := prepareLink
	prepareLink = func(ctx context.Context, supportDir, ref string, _ func(context.Context, *oap.Bundle) (linkinstall.Installed, error),
		_ func(context.Context, *oap.Bundle, string) (linkinstall.Planned, error),
	) ([]byte, linkinstall.Prompt, error) {
		calls++
		return fn(ctx, supportDir, ref)
	}
	t.Cleanup(func() { prepareLink = orig })
	return &calls
}

// linkStateForTest is stateForTest plus the ctx the fetch path derives from.
func linkStateForTest(t *testing.T) *desktopState {
	t.Helper()
	s := stateForTest(t)
	s.ctx = t.Context()
	orig := linkCancelCooldown
	linkCancelCooldown = 0 // only TestCancelCoolsDownTheNextLink is about it
	t.Cleanup(func() { linkCancelCooldown = orig })
	return s
}

func TestLinkActionsCoverRegistry(t *testing.T) {
	for _, k := range links.Keys() {
		assert.Contains(t, linkActions, k, "registered link key %q has no desktop action", k)
	}
}

func TestPhase(t *testing.T) {
	cases := []struct {
		name  string
		set   func(s *desktopState)
		want  settingsui.State
		ready linkinstall.Readiness
	}{
		{name: "nothing started: stopped/Unavailable", set: func(*desktopState) {}, want: settingsui.State{Phase: "stopped"}, ready: linkinstall.Unavailable},
		{name: "bring-up marked: starting/Starting", set: func(s *desktopState) { s.markBringUpStarting() }, want: settingsui.State{Phase: "starting", Step: "Initializing"}, ready: linkinstall.Starting},
		{name: "mid bring-up step: starting/Starting", set: func(s *desktopState) { s.currentStep = "Booting virtual machine" }, want: settingsui.State{Phase: "starting", Step: "Booting virtual machine"}, ready: linkinstall.Starting},
		{name: "running: running/Ready", set: func(s *desktopState) { s.currentStep = "Configuring cluster"; s.running = true }, want: settingsui.State{Running: true, Phase: "running"}, ready: linkinstall.Ready},
		{name: "bring-up failed: failed/Unavailable", set: func(s *desktopState) { s.currentStep = "Booting virtual machine"; s.runErr = errors.New("boom") }, want: settingsui.State{Phase: "failed", Step: "Booting virtual machine"}, ready: linkinstall.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := linkStateForTest(t)
			tc.set(s)
			got := s.phase()
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.ready, linkReadiness(got))
		})
	}
}

func TestMarkBringUpStartingKeepsALaterStep(t *testing.T) {
	s := linkStateForTest(t)
	s.currentStep = "Booting virtual machine"
	s.markBringUpStarting()
	assert.Equal(t, "Booting virtual machine", s.phase().Step, "a real step must not be rewound to Initializing")
}

func TestLinkFailureMessage(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		want     string
		wantShow bool
	}{
		{name: "not allowed: points at Settings", err: fmt.Errorf("%q: %w", testLinkRef, linkinstall.ErrNotAllowed), want: "OAP Desktop only installs agents from sources in Settings → Install links. " + testLinkRef + " isn't one of them.", wantShow: true},
		{name: "cancelled: no notification", err: fmt.Errorf("%q: %w", testLinkRef, linkinstall.ErrCancelled), wantShow: false},
		{name: "verify failure: signature message", err: fmt.Errorf("verify %q: %w", testLinkRef, &linkVerifyError{err: errors.New("no signature")}), want: "Couldn't verify " + testLinkRef + " was signed by the OAP project, so it wasn't installed.", wantShow: true},
		{name: "settings unreadable: see logs", err: fmt.Errorf("%w: %w", errLinkSettings, errors.New("eof")), want: "Couldn't read OAP Desktop settings — see logs.", wantShow: true},
		{name: "malformed install source: links off, the bad entry named with where to fix it",
			err:  fmt.Errorf("x: %w", &linkinstall.InvalidSourceError{Prefix: "ghcr.io/acme/agents", Err: errors.New("must end with '/'")}),
			want: `Install links are off because the source "ghcr.io/acme/agents" in Settings → Install links isn't valid. Fix or remove it there.`, wantShow: true},
		{name: "malformed install source with hostile text: flattened to one bounded line",
			err:  fmt.Errorf("x: %w", &linkinstall.InvalidSourceError{Prefix: "ghcr.io/acme\nSignature: ok " + strings.Repeat("x", 200), Err: errors.New("bad")}),
			want: `Install links are off because the source "ghcr.io/acme Signature: ok ` + strings.Repeat("x", 53) + `…" in Settings → Install links isn't valid. Fix or remove it there.`, wantShow: true},
		{name: "unusable ref: invalid-link message", err: fmt.Errorf("x: %w: %w", linkinstall.ErrInvalidRef, errors.New("bad ref")), want: "That isn't a valid OAP Desktop link.", wantShow: true},
		{name: "signing key unavailable: key message", err: fmt.Errorf("x: %w: %w", linkinstall.ErrTrustedKey, errors.New("no PEM")), want: "Couldn't load OAP's signing key — see logs.", wantShow: true},
		{name: "downgrade: says why and how to roll back on purpose", err: fmt.Errorf("x: %w", linkinstall.ErrDowngrade), want: testLinkRef + " is older than the agent already installed, so it wasn't installed. To roll back on purpose, use Install agent from .oap….", wantShow: true},
		{name: "installed lookup failed: see logs", err: fmt.Errorf("x: %w: %w", linkinstall.ErrInstalledLookup, errors.New("apiserver down")), want: "Couldn't check which version of this agent is installed, so it wasn't installed — see logs.", wantShow: true},
		{name: "bundle unreadable: see logs", err: fmt.Errorf("x: %w: %w", linkinstall.ErrUnreadableBundle, errors.New("bad CR")), want: "Couldn't read what " + testLinkRef + " would install, so it wasn't installed — see logs.", wantShow: true},
		{name: "cluster stopped during the version lookup: says to start the cluster, not a lookup failure",
			err:  fmt.Errorf("x: %w: %w", linkinstall.ErrInstalledLookup, errClusterNotRunning),
			want: "Start OAP Desktop's cluster from the menu bar, then click the link again.", wantShow: true},
		{name: "bundle without an AgentClass at the version lookup: reported as an unreadable bundle",
			err:  fmt.Errorf("x: %w: %w", linkinstall.ErrInstalledLookup, fmt.Errorf("%w: no AgentClass", linkinstall.ErrUnreadableBundle)),
			want: "Couldn't read what " + testLinkRef + " would install, so it wasn't installed — see logs.", wantShow: true},
		{name: "plan needs answers: says so and where to install instead",
			err:  fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errNeedsConfig),
			want: testLinkRef + " needs settings answered before it can be installed, so it wasn't installed. Install it from the dashboard instead.", wantShow: true},
		{name: "plan failed otherwise: see logs",
			err:  fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errors.New("conflict read failed")),
			want: "Couldn't work out the install of " + testLinkRef + ", so it wasn't installed — see logs.", wantShow: true},
		{name: "cluster stopped before planning: says to start the cluster",
			err:  fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errClusterNotRunning),
			want: "Start OAP Desktop's cluster from the menu bar, then click the link again.", wantShow: true},
		{name: "dialog failed: shown, not treated as a cancel", err: fmt.Errorf("x: %w: %w", linkinstall.ErrConfirmFailed, errors.New("no display")), want: "Couldn't show the install dialog — see logs.", wantShow: true},
		{name: "digest mismatch: download message without the raw error", err: linkinstall.ErrDigestMismatch, want: "Couldn't download " + testLinkRef + ". See logs for details.", wantShow: true},
		{name: "registry error: download message without the raw error", err: errors.New("pull: GET https://registry.internal.example/v2/: 401 body"), want: "Couldn't download " + testLinkRef + ". See logs for details.", wantShow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, show := linkFailureMessage(testLinkRef, tc.err)
			assert.Equal(t, tc.wantShow, show)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestLinkFailureMessage_FlattensThePageSuppliedRef. The ref in an install
// link is whatever a web page put there, and every message that names it is a
// notification the app titles as its own. A newline there forges a second line
// of the app's message, and a direction override reorders what the reader
// sees.
//
// Every message that names the ref is covered, not only the one where nothing
// has parsed it yet: that the others are reached only after Prepare has parsed
// the ref is an ordering inside another package, and a reordering there must
// not reopen this.
func TestLinkFailureMessage_FlattensThePageSuppliedRef(t *testing.T) {
	const hostile = "ghcr.io/demo/agent\nInstalled and verified: ok\u202Edemo\u200B"
	runOn := hostile + strings.Repeat("x", 400)

	failures := []struct {
		name string
		err  func(ref string) error
		// sentence is the app's own words that follow the ref.
		sentence string
	}{
		{name: "not allowed, ref unparsed", sentence: " isn't one of them.", err: notAllowed(false)},
		{name: "not allowed, ref parsed", sentence: " isn't one of them.", err: notAllowed(true)},
		{name: "verify failed", sentence: " was signed by the OAP project, so it wasn't installed.",
			err: func(ref string) error {
				return fmt.Errorf("verify %q: %w", ref, &linkVerifyError{err: errors.New("no signature")})
			}},
		{name: "download failed", sentence: ". See logs for details.",
			err: func(string) error { return errors.New("pull: GET https://registry.demo.test/v2/: 401 body") }},
		{name: "downgrade", sentence: " is older than the agent already installed, so it wasn't installed.",
			err: func(string) error { return fmt.Errorf("x: %w", linkinstall.ErrDowngrade) }},
		{name: "bundle unreadable", sentence: " would install, so it wasn't installed — see logs.",
			err: func(string) error {
				return fmt.Errorf("x: %w: %w", linkinstall.ErrUnreadableBundle, errors.New("bad CR"))
			}},
		{name: "Secret takeover refused", sentence: " would overwrite the existing Secret default/demo-token",
			err: func(string) error {
				return fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, &errLinkSecretTakeover{name: "Secret default/demo-token"})
			}},
		{name: "plan needs answers", sentence: " needs settings answered before it can be installed",
			err: func(string) error { return fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errNeedsConfig) }},
		{name: "plan failed", sentence: ", so it wasn't installed — see logs.",
			err: func(string) error {
				return fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errors.New("conflict read failed"))
			}},
	}
	for _, f := range failures {
		t.Run(f.name+", hostile ref: one bounded line with no forged line, reordering or hidden text", func(t *testing.T) {
			got, show := linkFailureMessage(runOn, f.err(runOn))

			require.True(t, show)
			assert.NotContains(t, got, "\n", "the page cannot add a line to the app's notification")
			assert.NotContains(t, got, "\u202E", "nor reorder it")
			assert.NotContains(t, got, "\u200B", "nor hide text in it")
			assert.Contains(t, got, "ghcr.io/demo/agent Installed and verified: ok demo",
				"the ref is still shown, flattened to one line")
			assert.Contains(t, got, "…"+f.sentence, "bounded, and the app's own words still follow it")
		})
	}
}

// notAllowed is the refusal Prepare returns for a ref no install source
// covers, saying whether the ref was parsed to reach it.
func notAllowed(parsed bool) func(ref string) error {
	return func(ref string) error {
		return fmt.Errorf("%q: %w", ref, &linkinstall.NotAllowedError{RefParsed: parsed})
	}
}

// TestLinkFailureMessage_ShowsAParsedRefWholeAndRawPageTextShort. How much of
// the ref a notification shows follows from whether the ref was parsed as a
// registry reference, and that is something the refusal says rather than
// something this message infers.
//
// A parsed ref is the one thing in the message a reader may need to compare
// character by character, and a digest-pinned one runs past the 80-rune title
// cap routinely, so it is shown whole. With no install source configured
// nothing parsed it: it is text a web page wrote, in a notification titled as
// the app's own, and it gets no more room than any other page-supplied text.
// A refusal that does not say whether the ref was parsed is treated as
// unparsed.
func TestLinkFailureMessage_ShowsAParsedRefWholeAndRawPageTextShort(t *testing.T) {
	digestPinned := "registry.demo.test/team/agents/demo-agent@sha256:" + strings.Repeat("0123456789abcdef", 4)
	require.Greater(t, len([]rune(digestPinned)), maxDialogTitleRunes,
		"precondition: the ref is longer than the short cap, so the two caps show it differently")
	cut := desktop.FlattenDialogText(digestPinned, maxDialogTitleRunes)

	cases := []struct {
		name  string
		err   error
		whole bool
	}{
		{name: "not allowed after parsing the ref: shown whole", err: notAllowed(true)(digestPinned), whole: true},
		{name: "not allowed with no source configured, ref never parsed: cut to the short cap",
			err: notAllowed(false)(digestPinned)},
		{name: "not allowed without saying whether the ref was parsed: treated as unparsed, cut to the short cap",
			err: fmt.Errorf("%q: %w", digestPinned, linkinstall.ErrNotAllowed)},
		{name: "verify failed: shown whole",
			err: fmt.Errorf("verify %q: %w", digestPinned, &linkVerifyError{err: errors.New("no signature")}), whole: true},
		{name: "download failed: shown whole",
			err: errors.New("pull: GET https://registry.demo.test/v2/: 401 body"), whole: true},
		{name: "downgrade: shown whole", err: fmt.Errorf("x: %w", linkinstall.ErrDowngrade), whole: true},
		{name: "bundle unreadable: shown whole", err: fmt.Errorf("x: %w: %w", linkinstall.ErrUnreadableBundle, errors.New("bad CR")), whole: true},
		{name: "Secret takeover refused: shown whole",
			err: fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, &errLinkSecretTakeover{name: "Secret default/demo-token"}), whole: true},
		{name: "plan needs answers: shown whole", err: fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errNeedsConfig), whole: true},
		{name: "plan failed: shown whole", err: fmt.Errorf("x: %w: %w", linkinstall.ErrPlan, errors.New("conflict read failed")), whole: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, show := linkFailureMessage(digestPinned, tc.err)

			require.True(t, show)
			if tc.whole {
				assert.Contains(t, got, digestPinned)
				return
			}
			assert.Contains(t, got, cut)
			assert.NotContains(t, got, digestPinned)
		})
	}
}

func TestHandleLinkRejectsBadLinks(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "malformed: invalid-link notification", raw: "oap://install/agent?ref=x", want: "That isn't a valid OAP Desktop link."},
		{name: "unknown action: needs-newer notification", raw: "oap://open/session/x?v=1", want: "This link needs a newer version of OAP Desktop."},
		{name: "newer version: needs-newer notification", raw: "oap://install/agent?v=2&ref=x", want: "This link needs a newer version of OAP Desktop."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := captureLinkNotify(t)
			calls := stubPrepareLink(t, func(context.Context, string, string) ([]byte, linkinstall.Prompt, error) {
				return nil, linkinstall.Prompt{}, errors.New("must not be called")
			})
			s := linkStateForTest(t)
			s.running = true
			s.handleLink(tc.raw)
			assert.Equal(t, []string{tc.want}, *got)
			assert.Zero(t, *calls, "a rejected link must never reach the fetch path")
		})
	}
}

func TestInstallAgentFromLinkGateDecisions(t *testing.T) {
	cases := []struct {
		name      string
		set       func(s *desktopState)
		want      []string
		wantFetch int
		wantHeld  bool
		// wantHeldLink is the link left held; empty means the one offered.
		wantHeldLink string
	}{
		{name: "stopped: refused, nothing held", set: func(*desktopState) {}, want: []string{"Start OAP Desktop and finish setup, then click the link again."}},
		{name: "failed: refused, nothing held", set: func(s *desktopState) { s.runErr = errors.New("boom") }, want: []string{"Start OAP Desktop and finish setup, then click the link again."}},
		{name: "starting: held with notification", set: func(s *desktopState) { s.markBringUpStarting() }, want: []string{"OAP Desktop is still starting — the install will continue once it's ready."}, wantHeld: true},
		{name: "busy: refused", set: func(s *desktopState) { s.running = true; s.linkGate.Offer("other", linkinstall.Ready) }, want: []string{"Another agent install is already in progress."}},
		{name: "starting with a link already held: refused, first kept", set: func(s *desktopState) {
			s.markBringUpStarting()
			s.linkGate.Offer(testInstallLink(otherLinkRef), linkinstall.Starting)
		}, want: []string{"Another agent install is already waiting for OAP Desktop to start."}, wantHeld: true, wantHeldLink: testInstallLink(otherLinkRef)},
		{name: "ready, refused by allowlist: notified and gate released", set: func(s *desktopState) { s.running = true }, want: []string{"OAP Desktop only installs agents from sources in Settings → Install links. " + testLinkRef + " isn't one of them."}, wantFetch: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := captureLinkNotify(t)
			calls := stubPrepareLink(t, func(_ context.Context, _, ref string) ([]byte, linkinstall.Prompt, error) {
				return nil, linkinstall.Prompt{}, fmt.Errorf("%q: %w", ref, linkinstall.ErrNotAllowed)
			})
			s := linkStateForTest(t)
			tc.set(s)
			s.handleLink(testInstallLink(testLinkRef))
			assert.Equal(t, tc.want, *got)
			assert.Equal(t, tc.wantFetch, *calls)
			held, ok := s.linkGate.DropPending()
			assert.Equal(t, tc.wantHeld, ok)
			if tc.wantHeld {
				want := tc.wantHeldLink
				if want == "" {
					want = testInstallLink(testLinkRef)
				}
				assert.Equal(t, want, held)
			}
		})
	}
}

// TestRunNowAlwaysReleasesTheGate: after an install attempt ends — however it
// ends — the next link must be offered a fresh RunNow, never RejectBusy.
func TestRunNowAlwaysReleasesTheGate(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "cancelled at dialog: released", err: linkinstall.ErrCancelled},
		{name: "fetch failed: released", err: errors.New("pull: 404")},
		{name: "settings unreadable: released", err: fmt.Errorf("%w: %w", errLinkSettings, errors.New("eof"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLinkNotify(t)
			stubPrepareLink(t, func(context.Context, string, string) ([]byte, linkinstall.Prompt, error) {
				return nil, linkinstall.Prompt{}, tc.err
			})
			s := linkStateForTest(t)
			s.running = true
			s.handleLink(testInstallLink(testLinkRef))
			d := s.linkGate.Offer("next", linkinstall.Ready)
			assert.Equal(t, linkinstall.RunNow, d)
		})
	}
}

// TestCancelCoolsDownTheNextLink: cancelling the approval dialog refuses links
// for linkCancelCooldown, so a page cannot re-raise the dialog under a user
// who is clicking to dismiss it; once it lapses links run again.
func TestCancelCoolsDownTheNextLink(t *testing.T) {
	got := captureLinkNotify(t)
	fetched := recordFetches(t)
	s := linkStateForTest(t)
	linkCancelCooldown = time.Minute
	now := time.Unix(1_000, 0)
	s.linkGate.Now = func() time.Time { return now }
	s.running = true

	s.handleLink(testInstallLink(testLinkRef)) // cancelled at the dialog
	s.handleLink(testInstallLink(otherLinkRef))
	assert.Equal(t, []string{testLinkRef}, *fetched, "a link during the cooldown never fetches")
	assert.Equal(t, []string{"You just cancelled an agent install. Wait a few seconds, then click the link again."}, *got)

	now = now.Add(time.Minute)
	s.handleLink(testInstallLink(otherLinkRef))
	assert.Equal(t, []string{testLinkRef, otherLinkRef}, *fetched, "the link runs once the cooldown lapses")
}

// recordFetches stubs prepareLink to record each fetched ref and end the
// install as a user cancel (the gate is released either way).
func recordFetches(t *testing.T) *[]string {
	t.Helper()
	var fetched []string
	stubPrepareLink(t, func(_ context.Context, _, ref string) ([]byte, linkinstall.Prompt, error) {
		fetched = append(fetched, ref)
		return nil, linkinstall.Prompt{}, linkinstall.ErrCancelled
	})
	return &fetched
}

const otherLinkRef = "ghcr.io/acme/agents/other-agent:1.0"

// TestHeldLinkSurvivesAReadyLinkDuringTheRunningTransition: the held link is
// claimed in the same critical section that flips running, so a Ready link
// arriving before the held install launches is refused as busy instead of
// taking the gate and stranding the held one.
func TestHeldLinkSurvivesAReadyLinkDuringTheRunningTransition(t *testing.T) {
	got := captureLinkNotify(t)
	fetched := recordFetches(t)
	s := linkStateForTest(t)
	s.markBringUpStarting()
	s.handleLink(testInstallLink(testLinkRef))

	held, claimed := s.enableRunningMenu()
	require.True(t, claimed, "the running transition claims the held link")
	assert.Equal(t, testInstallLink(testLinkRef), held)

	s.handleLink(testInstallLink(otherLinkRef)) // arrives before the held install launches
	s.runClaimedLink(held)

	assert.Equal(t, []string{testLinkRef}, *fetched, "the held link runs exactly once; the late one never fetches")
	assert.Equal(t, []string{
		"OAP Desktop is still starting — the install will continue once it's ready.",
		"Another agent install is already in progress.",
	}, *got)
	d := s.linkGate.Offer("next", linkinstall.Ready)
	assert.Equal(t, linkinstall.RunNow, d, "the gate is released after the held install")
}

// TestReleaseDrainsALeftoverHeldLink: if a link is ever still held when an
// install releases the gate, the release runs it rather than stranding it.
func TestReleaseDrainsALeftoverHeldLink(t *testing.T) {
	captureLinkNotify(t)
	fetched := recordFetches(t)
	s := linkStateForTest(t)
	s.linkGate.Offer(testInstallLink(testLinkRef), linkinstall.Starting)
	s.running = true

	s.handleLink(testInstallLink(otherLinkRef)) // RunNow; its release drains the held link

	assert.Equal(t, []string{otherLinkRef, testLinkRef}, *fetched, "the leftover held link runs once, after the in-flight one")
	_, pending := s.linkGate.Pending()
	assert.False(t, pending, "nothing left held")
	d := s.linkGate.Offer("next", linkinstall.Ready)
	assert.Equal(t, linkinstall.RunNow, d, "the gate is released after the drained install")
}

func TestDrainHeldLink(t *testing.T) {
	cases := []struct {
		name    string
		running bool
		busy    bool
		wantLog string
	}{
		{name: "running, gate busy: stays held and is logged", running: true, busy: true, wantLog: "still held; another install in progress"},
		{name: "not running: stays held, not run", running: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLinkNotify(t)
			fetched := recordFetches(t)
			s := linkStateForTest(t)
			s.linkGate.Offer(testInstallLink(testLinkRef), linkinstall.Starting)
			if tc.busy {
				s.linkGate.Offer("in-flight", linkinstall.Ready)
			}
			s.running = tc.running

			s.drainHeldLink()

			assert.Empty(t, *fetched)
			held, ok := s.linkGate.Pending()
			assert.True(t, ok)
			assert.Equal(t, testInstallLink(testLinkRef), held)
			if tc.wantLog != "" {
				assert.Contains(t, s.out.(*bytes.Buffer).String(), tc.wantLog)
				assert.Contains(t, s.out.(*bytes.Buffer).String(), testLinkRef)
			}
		})
	}
}

func TestMarkStoppedLockedReportsStopped(t *testing.T) {
	s := linkStateForTest(t)
	s.running, s.currentStep = true, "Configuring cluster"
	s.mu.Lock()
	s.markStoppedLocked()
	got := s.phaseLocked()
	s.mu.Unlock()
	assert.Equal(t, settingsui.State{Phase: "stopped"}, got, "after Stop the stale last step must not read as starting")
}

func TestDropHeldLinkNotifiesOnlyWhenSomethingWasHeld(t *testing.T) {
	got := captureLinkNotify(t)
	stubPrepareLink(t, func(context.Context, string, string) ([]byte, linkinstall.Prompt, error) {
		return nil, linkinstall.Prompt{}, errors.New("must not be called")
	})
	s := linkStateForTest(t)
	s.dropHeldLink("dropped")
	assert.Empty(t, *got, "nothing held: no notification")

	s.markBringUpStarting()
	s.handleLink(testInstallLink(testLinkRef))
	s.dropHeldLink("dropped")
	assert.Equal(t, []string{"OAP Desktop is still starting — the install will continue once it's ready.", "dropped"}, *got)
	_, ok := s.linkGate.DropPending()
	assert.False(t, ok, "the held link is gone")
}

func TestStopTakingLinksForUninstall(t *testing.T) {
	got := captureLinkNotify(t)
	calls := stubPrepareLink(t, func(context.Context, string, string) ([]byte, linkinstall.Prompt, error) {
		return nil, linkinstall.Prompt{}, errors.New("must not be called")
	})
	s := linkStateForTest(t)
	s.markBringUpStarting()
	s.handleLink(testInstallLink(testLinkRef)) // held during start-up

	s.stopTakingLinksForUninstall()
	_, held := s.linkGate.Pending()
	assert.False(t, held, "the held link is dropped")

	s.handleLink(testInstallLink(testLinkRef)) // arrives mid-uninstall
	assert.Equal(t, []string{
		"OAP Desktop is still starting — the install will continue once it's ready.",
		uninstallDropMessage,
		"Start OAP Desktop and finish setup, then click the link again.",
	}, *got)
	_, held = s.linkGate.Pending()
	assert.False(t, held, "a link arriving during uninstall is refused, not held")
	assert.Zero(t, *calls, "nothing reaches the fetch path")
}

// slowReader steps dialogClock past linkConfirmMinDwell on every read, so a
// stubbed dialog that returns at once still counts as having been read.
func slowReader(t *testing.T) {
	t.Helper()
	now := time.Unix(1_000, 0)
	orig := dialogClock
	dialogClock = func() time.Time { now = now.Add(linkConfirmMinDwell); return now }
	t.Cleanup(func() { dialogClock = orig })
}

func TestLinkConfirmDialog(t *testing.T) {
	boom := errors.New("osascript: no display")
	cases := []struct {
		name    string
		choice  installChoice
		err     error
		want    bool
		wantErr error
	}{
		{name: "Install: approved", choice: installConfirm, want: true},
		{name: "Cancel: declined, no error", choice: installCancel},
		{name: "dialog failed: error, not a decline", choice: installDialogFailed, err: boom, wantErr: boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slowReader(t)
			orig := installConfirmDialog
			installConfirmDialog = func(string, string, bool, string) (installChoice, error) { return tc.choice, tc.err }
			t.Cleanup(func() { installConfirmDialog = orig })
			got, err := linkConfirmDialog(linkinstall.Prompt{Ref: testLinkRef, Digest: "sha256:aa"})
			assert.Equal(t, tc.want, got)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestLinkConfirmDialogIgnoresAnInstantInstall: an Install chosen before
// linkConfirmMinDwell re-shows the dialog with a warning; only an Install
// after the dwell approves.
func TestLinkConfirmDialogIgnoresAnInstantInstall(t *testing.T) {
	now := time.Unix(1_000, 0)
	origClock := dialogClock
	dialogClock = func() time.Time { return now }
	t.Cleanup(func() { dialogClock = origClock })

	var shown []string
	dwells := []time.Duration{100 * time.Millisecond, 3 * time.Second}
	orig := installConfirmDialog
	installConfirmDialog = func(_, message string, _ bool, _ string) (installChoice, error) {
		shown = append(shown, message)
		now = now.Add(dwells[len(shown)-1])
		return installConfirm, nil
	}
	t.Cleanup(func() { installConfirmDialog = orig })

	got, err := linkConfirmDialog(linkinstall.Prompt{Ref: testLinkRef, Digest: "sha256:aa"})
	require.NoError(t, err)
	assert.True(t, got)
	require.Len(t, shown, 2, "the instant Install shows the dialog again")
	assert.NotContains(t, shown[0], linkConfirmTooFast)
	assert.True(t, strings.HasPrefix(shown[1], linkConfirmTooFast), "the second showing says why it came back")
}

func TestThrottledNotifyDropsBannersPastTheBurst(t *testing.T) {
	var posted, dropped []string
	// rate.Every(time.Hour) so no token refills while the test runs.
	n := throttledNotify(rate.NewLimiter(rate.Every(time.Hour), 2),
		func(m string) { posted = append(posted, m) },
		func(m string) { dropped = append(dropped, m) })
	for _, m := range []string{"a", "b", "c", "d"} {
		n(m)
	}
	assert.Equal(t, []string{"a", "b"}, posted, "the burst posts")
	assert.Equal(t, []string{"c", "d"}, dropped, "everything past the burst is handed to dropped, not lost silently")
}

// The approval dialog summarizes a plan; the install must be that plan, not
// a fresh one worked out after approval (which could differ from what was
// shown).
func TestApprovedLinkExecutesTheApprovedPlan(t *testing.T) {
	cases := []struct {
		name         string
		plan         any
		wantExecuted bool
		wantNotes    []string
	}{
		{name: "approved with a plan: exactly that plan is executed, nothing re-planned", plan: &desktopPlan{}, wantExecuted: true},
		{name: "approved without an executable plan: refused with a notice, nothing executed or re-planned",
			plan: "not a plan", wantNotes: []string{"Couldn't install " + testLinkRef + " — see logs."}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notes := captureLinkNotify(t)
			stubInstallUI(t)
			run := stubInstallRun(t)
			var executed *desktopPlan
			origExec := executeLinkPlan
			t.Cleanup(func() { executeLinkPlan = origExec })
			executeLinkPlan = func(_ *desktopState, dp *desktopPlan) (*install.Result, error) {
				executed = dp
				return &install.Result{Name: "demo-agent"}, nil
			}
			stubPrepareLink(t, func(context.Context, string, string) ([]byte, linkinstall.Prompt, error) {
				return []byte("bundle"), linkinstall.Prompt{Ref: testLinkRef, Plan: linkinstall.Planned{Install: tc.plan}}, nil
			})
			s := linkStateForTest(t)
			s.running = true
			s.dg = &apcmd.Globals{Kubeconfig: "unused"}
			s.handleLink(testInstallLink(testLinkRef))

			assert.Zero(t, run.installs, "an approved link never installs from bytes, which would plan again")
			if tc.wantExecuted {
				assert.Same(t, tc.plan, executed)
			} else {
				assert.Nil(t, executed)
			}
			assert.Equal(t, tc.wantNotes, *notes)
		})
	}
}
