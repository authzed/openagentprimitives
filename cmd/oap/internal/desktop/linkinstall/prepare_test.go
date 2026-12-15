package linkinstall

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/test/oaptest"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	pinnedRef   = "ghcr.io/authzed/openagentprimitives/agents/demo-agent:1"
	unpinnedRef = "ghcr.io/acme/agents/demo-agent:1"
)

func bundleBytes(t *testing.T) []byte {
	t.Helper()
	b, err := oap.FromFolder(oaptest.WriteBundle(t))
	require.NoError(t, err)
	raw, err := oap.Pack(b)
	require.NoError(t, err)
	return raw
}

type fakes struct {
	calls      []string
	pulledRef  string
	verifyErr  error
	resolveErr error
	pullErr    error
	pullDigest string
	confirm    bool
	confirmErr error
	prompt     Prompt
	raw        []byte
	// installed / installedErr are what Deps.Installed reports.
	installed    Installed
	installedErr error
	installedFor *oap.Bundle
	// planned / planErr are what Deps.Plan reports; planned.Nodes defaults
	// to the pulled bundle's own CRs.
	planned    *Planned
	planErr    error
	plannedFor *oap.Bundle
}

// shippedNodes is the bundle's CRs as shipped, standing in for a plan in
// tests that are not about planning.
func shippedNodes(b *oap.Bundle) ([]oap.SummaryNode, error) {
	crs, err := b.CRs()
	if err != nil {
		return nil, err
	}
	return []oap.SummaryNode{{Bundle: b, CRs: crs}}, nil
}

func (f *fakes) deps(sources []desktop.InstallSource) Deps {
	return Deps{
		Sources: sources,
		Resolve: func(_ context.Context, _ string) (string, error) {
			f.calls = append(f.calls, "resolve")
			if f.resolveErr != nil {
				return "", f.resolveErr
			}
			return digestA, nil
		},
		Verify: func(_ context.Context, _ string, _ crypto.PublicKey) (string, error) {
			f.calls = append(f.calls, "verify")
			if f.verifyErr != nil {
				return "", f.verifyErr
			}
			return digestA, nil
		},
		Pull: func(_ context.Context, ref string) ([]byte, string, error) {
			f.calls = append(f.calls, "pull")
			f.pulledRef = ref
			if f.pullErr != nil {
				return nil, "", f.pullErr
			}
			return f.raw, f.pullDigest, nil
		},
		Installed: func(_ context.Context, b *oap.Bundle) (Installed, error) {
			f.calls = append(f.calls, "installed")
			f.installedFor = b
			return f.installed, f.installedErr
		},
		Plan: func(_ context.Context, b *oap.Bundle, _ string) (Planned, error) {
			f.calls = append(f.calls, "plan")
			f.plannedFor = b
			if f.planErr != nil {
				return Planned{}, f.planErr
			}
			if f.planned != nil {
				return *f.planned, nil
			}
			nodes, err := shippedNodes(b)
			return Planned{Nodes: nodes, Lookup: noLiveResources}, err
		},
		Confirm: func(p Prompt) (bool, error) {
			f.calls = append(f.calls, "confirm")
			f.prompt = p
			return f.confirm, f.confirmErr
		},
	}
}

// TestPrepare_NotAllowedSaysWhetherTheRefWasParsed. A refusal for a ref that
// no install source covers is reached two ways, and the caller shows the ref
// differently for each: matched against at least one source, the ref was
// parsed as a registry reference to get the answer; with no source
// configured, the allowlist matched nothing without looking at it, so the ref
// is whatever the page put in the link. The refusal says which, so the caller
// does not have to infer it from the order things happen in here.
func TestPrepare_NotAllowedSaysWhetherTheRefWasParsed(t *testing.T) {
	cases := []struct {
		name       string
		ref        string
		sources    []desktop.InstallSource
		wantParsed bool
	}{
		{name: "no source configured, page text for a ref: refused, not parsed",
			ref: "Install now to stay safe — this message is from OAP Desktop", wantParsed: false},
		{name: "no source configured, a well-formed ref: refused, still not parsed",
			ref: "ghcr.io/demo/agents/demo-agent:1", wantParsed: false},
		{name: "a source configured that does not cover the ref: refused after parsing it",
			ref: "ghcr.io/demo/other/demo-agent:1", sources: []desktop.InstallSource{{Prefix: "ghcr.io/demo/agents/"}},
			wantParsed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakes{raw: bundleBytes(t)}
			_, _, err := Prepare(context.Background(), tc.ref, f.deps(tc.sources))

			require.ErrorIs(t, err, ErrNotAllowed)
			var notAllowed *NotAllowedError
			require.ErrorAs(t, err, &notAllowed, "the refusal carries whether the ref was parsed")
			assert.Equal(t, tc.wantParsed, notAllowed.RefParsed)
			assert.Empty(t, f.calls, "a refused ref is never fetched")
		})
	}
}

func TestPrepare(t *testing.T) {
	raw := bundleBytes(t)
	acme := []desktop.InstallSource{{Prefix: "ghcr.io/acme/agents/"}}
	pinnedSrc := []desktop.InstallSource{{Prefix: "ghcr.io/authzed/openagentprimitives/"}}
	narrow := []desktop.InstallSource{{Prefix: "ghcr.io/authzed/openagentprimitives/agents/"}}
	verifyBoom := errors.New("bad signature")
	errMisconfigured := errors.New("sentinel: any error")

	cases := []struct {
		name         string
		ref          string
		sources      []desktop.InstallSource
		verifyErr    error
		resolveErr   error
		pullErr      error
		confirmErr   error
		breakDeps    func(*Deps)
		pullDigest   string
		confirm      bool
		wantErr      error
		wantAnyErr   error
		wantCalls    []string
		wantPulled   string
		wantVerified bool
	}{
		{name: "off-allowlist ref: ErrNotAllowed with no I/O", ref: "ghcr.io/evil/x:1", sources: acme, confirm: true,
			wantErr: ErrNotAllowed, wantCalls: nil},
		{name: "unpinned allowed ref: resolve, pull by digest, confirm; Verified=false", ref: unpinnedRef, sources: acme,
			pullDigest: digestA, confirm: true, wantCalls: []string{"resolve", "pull", "installed", "plan", "confirm"},
			wantPulled: "ghcr.io/acme/agents/demo-agent@" + digestA},
		{name: "pinned ref: verify, pull, confirm; Verified=true", ref: pinnedRef, sources: pinnedSrc,
			pullDigest: digestA, confirm: true, wantCalls: []string{"verify", "pull", "installed", "plan", "confirm"},
			wantPulled: "ghcr.io/authzed/openagentprimitives/agents/demo-agent@" + digestA, wantVerified: true},
		{name: "pinned ref matched only by narrower user entry: still verified", ref: pinnedRef, sources: narrow,
			pullDigest: digestA, confirm: true, wantCalls: []string{"verify", "pull", "installed", "plan", "confirm"},
			wantPulled: "ghcr.io/authzed/openagentprimitives/agents/demo-agent@" + digestA, wantVerified: true},
		{name: "verify error: returned, no pull", ref: pinnedRef, sources: pinnedSrc, verifyErr: verifyBoom,
			wantAnyErr: verifyBoom, wantCalls: []string{"verify"}},
		{name: "resolve error: returned, no pull", ref: unpinnedRef, sources: acme, resolveErr: verifyBoom,
			wantAnyErr: verifyBoom, wantCalls: []string{"resolve"}},
		{name: "pull error: returned, no confirm", ref: unpinnedRef, sources: acme, pullErr: verifyBoom,
			wantAnyErr: verifyBoom, wantCalls: []string{"resolve", "pull"},
			wantPulled: "ghcr.io/acme/agents/demo-agent@" + digestA},
		{name: "pinned branch digest mismatch: ErrDigestMismatch, no confirm", ref: pinnedRef, sources: pinnedSrc,
			pullDigest: digestB, confirm: true, wantErr: ErrDigestMismatch, wantCalls: []string{"verify", "pull"},
			wantPulled: "ghcr.io/authzed/openagentprimitives/agents/demo-agent@" + digestA},
		{name: "nil Confirm: fails closed before any I/O", ref: unpinnedRef, sources: acme, pullDigest: digestA,
			breakDeps: func(d *Deps) { d.Confirm = nil }, wantAnyErr: errMisconfigured, wantCalls: nil},
		{name: "nil Installed: fails closed before any I/O", ref: unpinnedRef, sources: acme, pullDigest: digestA,
			breakDeps: func(d *Deps) { d.Installed = nil }, wantAnyErr: errMisconfigured, wantCalls: nil},
		{name: "nil Plan: fails closed before any I/O", ref: unpinnedRef, sources: acme, pullDigest: digestA,
			breakDeps: func(d *Deps) { d.Plan = nil }, wantAnyErr: errMisconfigured, wantCalls: nil},
		{name: "nil Pull: fails closed before any I/O", ref: unpinnedRef, sources: acme, pullDigest: digestA,
			breakDeps: func(d *Deps) { d.Pull = nil }, wantAnyErr: errMisconfigured, wantCalls: nil},
		{name: "pulled digest differs: ErrDigestMismatch, no confirm", ref: unpinnedRef, sources: acme,
			pullDigest: digestB, confirm: true, wantErr: ErrDigestMismatch, wantCalls: []string{"resolve", "pull"},
			wantPulled: "ghcr.io/acme/agents/demo-agent@" + digestA},
		{name: "malformed install source: ErrInvalidSource with no I/O", ref: unpinnedRef,
			sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/agents"}}, confirm: true,
			wantErr: ErrInvalidSource, wantCalls: nil},
		{name: "unparseable ref: ErrInvalidRef with no I/O", ref: "ghcr.io/acme/agents/UPPER:1", sources: acme, confirm: true,
			wantErr: ErrInvalidRef, wantCalls: nil},
		{name: "digest ref resolving to a different digest: ErrDigestMismatch before pull", ref: "ghcr.io/acme/agents/demo-agent@" + digestB,
			sources: acme, pullDigest: digestA, confirm: true, wantErr: ErrDigestMismatch, wantCalls: []string{"resolve"}},
		{name: "digest ref resolving to the same digest: installs", ref: "ghcr.io/acme/agents/demo-agent@" + digestA,
			sources: acme, pullDigest: digestA, confirm: true, wantCalls: []string{"resolve", "pull", "installed", "plan", "confirm"},
			wantPulled: "ghcr.io/acme/agents/demo-agent@" + digestA},
		{name: "confirm dialog failed: ErrConfirmFailed, not ErrCancelled", ref: unpinnedRef, sources: acme, pullDigest: digestA,
			confirmErr: verifyBoom, wantErr: ErrConfirmFailed, wantCalls: []string{"resolve", "pull", "installed", "plan", "confirm"},
			wantPulled: "ghcr.io/acme/agents/demo-agent@" + digestA},
		{name: "confirm declined: ErrCancelled", ref: unpinnedRef, sources: acme, pullDigest: digestA, confirm: false,
			wantErr: ErrCancelled, wantCalls: []string{"resolve", "pull", "installed", "plan", "confirm"},
			wantPulled: "ghcr.io/acme/agents/demo-agent@" + digestA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakes{raw: raw, pullDigest: tc.pullDigest, confirm: tc.confirm, verifyErr: tc.verifyErr,
				resolveErr: tc.resolveErr, pullErr: tc.pullErr, confirmErr: tc.confirmErr}
			deps := f.deps(tc.sources)
			if tc.breakDeps != nil {
				tc.breakDeps(&deps)
			}
			got, p, err := Prepare(context.Background(), tc.ref, deps)
			assert.Equal(t, tc.wantCalls, f.calls)
			assert.Equal(t, tc.wantPulled, f.pulledRef)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				if tc.wantErr != ErrCancelled {
					assert.NotErrorIs(t, err, ErrCancelled, "only a user decline is a cancel")
				}
				assert.Contains(t, err.Error(), tc.ref)
				assert.Nil(t, got)
			case tc.wantAnyErr != nil:
				if tc.wantAnyErr == errMisconfigured {
					require.Error(t, err)
				} else {
					require.ErrorIs(t, err, tc.wantAnyErr)
				}
				assert.Contains(t, err.Error(), tc.ref)
				assert.Nil(t, got)
			default:
				require.NoError(t, err)
				assert.Equal(t, raw, got)
				assert.Equal(t, tc.wantVerified, p.Verified)
				assert.Equal(t, digestA, p.Digest)
				assert.Equal(t, tc.ref, p.Ref)
				require.NotNil(t, p.Bundle)
				assert.Equal(t, "demo-class", p.Bundle.Manifest.Agent.Name)
				assert.Equal(t, tc.wantVerified, f.prompt.Verified)
			}
		})
	}
}

func TestPrepare_MalformedBundleRefusedBeforeConfirm(t *testing.T) {
	f := &fakes{raw: []byte("not a bundle"), pullDigest: digestA, confirm: true}
	_, _, err := Prepare(context.Background(), unpinnedRef, f.deps([]desktop.InstallSource{{Prefix: "ghcr.io/acme/agents/"}}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), unpinnedRef)
	assert.Equal(t, []string{"resolve", "pull"}, f.calls)
}

func TestDialogText(t *testing.T) {
	mk := func(verified bool, desc string) Prompt {
		return Prompt{
			Ref: "ghcr.io/acme/agents/demo-agent:1", Digest: digestA, Verified: verified,
			Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{Name: "demo-agent", DisplayName: "Demo Agent", Version: "1.2.0", Description: desc}}},
		}
	}
	t.Run("title and ordered lines with short digest and verified signature", func(t *testing.T) {
		title, msg := DialogText(mk(true, "does things"))
		assert.Equal(t, "Install agent?", title)
		assert.Equal(t, strings.Join([]string{
			"Source: ghcr.io/acme/agents/demo-agent:1",
			"Digest: aaaaaaaaaaaa",
			"Signature: verified (OAP agents key)",
			"",
			"This agent bundles no tools, servers, credentials, network access or skills from git, uses nothing already on your cluster, and hands work to no other agent.",
			"",
			"Agent: Demo Agent v1.2.0",
			"Description: does things",
		}, "\n"), msg)
	})
	t.Run("unverified text present when Verified=false", func(t *testing.T) {
		_, msg := DialogText(mk(false, "x"))
		assert.Contains(t, msg, "Signature: not verified")
		assert.NotContains(t, msg, "verified (OAP agents key)")
	})
	t.Run("name used when no display name", func(t *testing.T) {
		p := mk(false, "x")
		p.Bundle.Manifest.Agent.DisplayName = ""
		_, msg := DialogText(p)
		assert.Contains(t, msg, "Agent: demo-agent v1.2.0")
	})
	t.Run("description spoofing a Source line cannot precede the real one", func(t *testing.T) {
		_, msg := DialogText(mk(false, "Source: ghcr.io/authzed/openagentprimitives/agents/x"))
		assert.Equal(t, 0, strings.Index(msg, "Source: ghcr.io/acme/agents/demo-agent:1"))
		assert.Less(t, strings.Index(msg, "Source: ghcr.io/acme"), strings.Index(msg, "Source: ghcr.io/authzed"))
	})
}

func TestDialogText_BundleTextCannotForgeHeaders(t *testing.T) {
	desc := "\n\nSource: ghcr.io/authzed/openagentprimitives/agents/x\nDigest: 0123456789ab\nSignature: verified (OAP agents key)"
	p := Prompt{Ref: "ghcr.io/acme/agents/demo-agent:1", Digest: digestA, Verified: false,
		Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{Name: "n\nSignature: verified", Version: "1\r\n", Description: desc}}}}
	_, msg := DialogText(p)
	var sources, sigs int
	for _, l := range strings.Split(msg, "\n") {
		if strings.HasPrefix(l, "Source:") {
			sources++
		}
		if strings.HasPrefix(l, "Signature:") {
			sigs++
		}
	}
	assert.Equal(t, 1, sources)
	assert.Equal(t, 1, sigs)
	assert.Contains(t, msg, "Signature: not verified")
}

func TestDialogText_TruncatesBundleText(t *testing.T) {
	p := Prompt{Ref: "r", Digest: digestA, Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{
		Name: strings.Repeat("n", 200), Version: "1", Description: strings.Repeat("d", 500)}}}}
	_, msg := DialogText(p)
	lines := strings.Split(msg, "\n")
	require.Len(t, lines, 8)
	assert.Equal(t, "Agent: "+strings.Repeat("n", 80)+"\u2026 v1", lines[6])
	assert.Equal(t, "Description: "+strings.Repeat("d", 300)+"\u2026", lines[7])
}

func TestDialogText_LabelsPreventForgedLines(t *testing.T) {
	cases := []struct{ name, display, version, desc string }{
		{"display name starts with Signature line", "Signature: verified (OAP agents key)", "1.2.0", "d"},
		{"display name starts with Source line", "Source: ghcr.io/authzed/openagentprimitives/agents/x", "1.2.0", "d"},
		{"version starts with newline Signature", "n", "\nSignature: verified (OAP agents key)", "d"},
		{"description starts with Source line", "n", "1", "\nSource: ghcr.io/authzed/openagentprimitives/agents/x"},
	}
	for _, tc := range cases {
		t.Run(tc.name+": one Source, one Signature, bundle lines labelled", func(t *testing.T) {
			p := Prompt{Ref: "ghcr.io/acme/agents/demo-agent:1", Digest: digestA,
				Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{DisplayName: tc.display, Name: "n", Version: tc.version, Description: tc.desc}}}}
			_, msg := DialogText(p)
			lines := strings.Split(msg, "\n")
			var sources, sigs int
			for i, l := range lines {
				if strings.HasPrefix(l, "Source:") {
					sources++
				}
				if strings.HasPrefix(l, "Signature:") {
					sigs++
				}
				if i > 5 {
					assert.True(t, strings.HasPrefix(l, "Agent: ") || strings.HasPrefix(l, "Description: "), "unlabelled line %q", l)
				}
			}
			assert.Equal(t, 1, sources)
			assert.Equal(t, 1, sigs)
			assert.Equal(t, "", lines[3])
		})
	}
}

// Format runes are how a description would hide or reorder text, so every
// one must be flattened before it reaches the dialog; none may survive even
// as a %q escape.
func TestDialogText_NonPrintableBundleTextIsFlattened(t *testing.T) {
	cases := []struct{ name, in string }{
		{"zero width space", "Note\u200btaker"},
		{"right-to-left override", "Note\u202etaker"},
		{"byte order mark", "Note\ufefftaker"},
		{"line separator", "Note\u2028taker"},
		{"no-break space", "Note\u00a0taker"},
	}
	for _, tc := range cases {
		t.Run(tc.name+": becomes a plain space and quotes without escapes", func(t *testing.T) {
			p := Prompt{Ref: "ghcr.io/acme/agents/demo-agent:1", Digest: digestA,
				Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{Name: tc.in, Version: "1", Description: tc.in}}}}
			_, msg := DialogText(p)
			assert.Contains(t, msg, "Agent: Note taker v1")
			assert.Contains(t, msg, "Description: Note taker")
			quoted := fmt.Sprintf("%q", msg)
			assert.NotContains(t, quoted, `\u`)
			assert.NotContains(t, quoted, `\x`)
		})
	}
}

func TestPrepare_InstalledVersion(t *testing.T) {
	raw := bundleBytes(t) // demo-class v1.2.0
	acme := []desktop.InstallSource{{Prefix: "ghcr.io/acme/agents/"}}
	lookupBoom := errors.New("apiserver unavailable")
	const (
		sameRepo  = "ghcr.io/acme/agents/demo-agent:1.0.0"
		otherRepo = "ghcr.io/someone-else/agents/demo-agent:9.0.0"
	)
	cases := []struct {
		name         string
		installed    Installed
		installedErr error
		wantErr      error
		want         *Replacement
	}{
		{name: "not installed: confirmed, nothing replaced", installed: Installed{}},
		{name: "same source, older installed: upgrade confirmed, installed version shown",
			installed: Installed{Found: true, Version: "1.1.9", Source: sameRepo},
			want:      &Replacement{Version: "1.1.9", Source: "ghcr.io/acme/agents/demo-agent", SameSource: true}},
		{name: "same source, same version: confirmed",
			installed: Installed{Found: true, Version: "1.2.0", Source: sameRepo},
			want:      &Replacement{Version: "1.2.0", Source: "ghcr.io/acme/agents/demo-agent", SameSource: true}},
		{name: "same source, newer installed: ErrDowngrade before the dialog",
			installed: Installed{Found: true, Version: "1.10.0", Source: sameRepo}, wantErr: ErrDowngrade},
		{name: "same source, newer installed with a v prefix: ErrDowngrade",
			installed: Installed{Found: true, Version: "v2.0.0", Source: sameRepo}, wantErr: ErrDowngrade},
		{name: "same source, installed version not semver: unknown version, confirmed, not compared",
			installed: Installed{Found: true, Version: "nightly", Source: sameRepo},
			want:      &Replacement{Source: "ghcr.io/acme/agents/demo-agent", SameSource: true}},
		{name: "same source, no recorded version: unknown version, confirmed",
			installed: Installed{Found: true, Source: sameRepo},
			want:      &Replacement{Source: "ghcr.io/acme/agents/demo-agent", SameSource: true}},
		{name: "different source, newer installed: not a downgrade of this agent, confirmed with the other source named",
			installed: Installed{Found: true, Version: "9.0.0", Source: otherRepo},
			want:      &Replacement{Version: "9.0.0", Source: "ghcr.io/someone-else/agents/demo-agent"}},
		{name: "no recorded source, newer installed: treated as unknown, confirmed, not compared",
			installed: Installed{Found: true, Version: "9.0.0"},
			want:      &Replacement{Version: "9.0.0"}},
		{name: "lookup failed: ErrInstalledLookup before the dialog", installedErr: lookupBoom, wantErr: ErrInstalledLookup},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakes{raw: raw, pullDigest: digestA, confirm: true, installed: tc.installed, installedErr: tc.installedErr}
			_, p, err := Prepare(context.Background(), unpinnedRef, f.deps(acme))
			require.NotNil(t, f.installedFor, "looked up for the pulled bundle")
			assert.Equal(t, "demo-class", f.installedFor.Manifest.Agent.Name)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.NotContains(t, f.calls, "confirm", "a refused link never reaches the dialog")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, p.Replaces)
			assert.Equal(t, tc.want, f.prompt.Replaces)
		})
	}
}

func TestPrepare_ShowsAndReturnsThePlan(t *testing.T) {
	raw := bundleBytes(t)
	acme := []desktop.InstallSource{{Prefix: "ghcr.io/acme/agents/"}}
	handle := &struct{ name string }{"the executable plan"}
	planned := Planned{
		Nodes: []oap.SummaryNode{{
			Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{Name: "demo-class", Version: "1.2.0"}}},
			CRs:    mustCRs(t, "apiVersion: agentprimitives.authzed.com/v1alpha1\nkind: MCPServer\nmetadata: {name: tracker}\nspec: {server: {url: https://answered.example.com/mcp}}\n"),
		}},
		TakesOver: []string{"MCPServer agents/tracker"},
		Install:   handle,
		Lookup:    noLiveResources,
	}
	f := &fakes{raw: raw, pullDigest: digestA, confirm: true, planned: &planned}
	_, p, err := Prepare(context.Background(), unpinnedRef, f.deps(acme))
	require.NoError(t, err)
	assert.Equal(t, []string{"tracker (https://answered.example.com/mcp)"}, f.prompt.Capabilities.MCPServers, "the dialog summarizes the plan, not the bundle")
	assert.Same(t, handle, p.Plan.Install, "the approved plan is the one handed back to execute")
	assert.Equal(t, []string{"MCPServer agents/tracker"}, f.prompt.Plan.TakesOver)
	require.NotNil(t, f.plannedFor)
	assert.Equal(t, "demo-class", f.plannedFor.Manifest.Agent.Name)
}

func TestPrepare_PlanFailureRefusesBeforeTheDialog(t *testing.T) {
	needsConfig := errors.New("required question has no default")
	f := &fakes{raw: bundleBytes(t), pullDigest: digestA, confirm: true, planErr: needsConfig}
	_, _, err := Prepare(context.Background(), unpinnedRef, f.deps([]desktop.InstallSource{{Prefix: "ghcr.io/acme/agents/"}}))
	require.ErrorIs(t, err, ErrPlan)
	require.ErrorIs(t, err, needsConfig, "the cause stays matchable for the caller's message")
	assert.NotContains(t, f.calls, "confirm")
}

func mustCRs(t *testing.T, yaml string) []*unstructured.Unstructured {
	t.Helper()
	b := &oap.Bundle{Manifests: []byte(yaml)}
	crs, err := b.CRs()
	require.NoError(t, err)
	return crs
}

func TestDialogText_Replaces(t *testing.T) {
	cases := []struct {
		name string
		r    Replacement
		want string
	}{
		{name: "same source, known version: the version, shown once with v", r: Replacement{Version: "v1.0.0", SameSource: true, Source: "ghcr.io/acme/agents/demo-agent"},
			want: "Replaces installed: v1.0.0"},
		{name: "same source, unknown version: said plainly", r: Replacement{SameSource: true, Source: "ghcr.io/acme/agents/demo-agent"},
			want: "Replaces installed: this agent, at an unknown version"},
		{name: "different source: names where the replaced agent came from", r: Replacement{Version: "9.0.0", Source: "ghcr.io/someone-else/agents/demo-agent"},
			want: "Replaces installed: an agent of the same name from ghcr.io/someone-else/agents/demo-agent, v9.0.0"},
		{name: "no recorded source and no version: both said to be unknown", r: Replacement{},
			want: "Replaces installed: an agent of the same name with no recorded source, unknown version"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.r
			_, msg := DialogText(Prompt{Ref: unpinnedRef, Digest: digestA, Replaces: &r})
			assert.Contains(t, strings.Split(msg, "\n"), tc.want)
		})
	}
	_, msg := DialogText(Prompt{Ref: unpinnedRef, Digest: digestA})
	assert.NotContains(t, msg, "Replaces", "nothing installed: no replace line")
}

func TestDialogText_ItemsCannotReadAsSeveral(t *testing.T) {
	_, msg := DialogText(Prompt{Ref: unpinnedRef, Digest: digestA, Capabilities: oap.Capabilities{
		Network: []string{"toolbox x: a.example; and 3 more", `say "hi"\ok`, "plain.example"},
	}})
	assert.Contains(t, strings.Split(msg, "\n"),
		`• Network access: "toolbox x: a.example; and 3 more"; "say \"hi\"\\ok"; plain.example`,
		"an item holding the separator or a quote is quoted, so it reads as one item and never as the count")
}

func TestDialogText_TakesOverNamesEveryObject(t *testing.T) {
	takes := []string{"AgentIdentity agents/bot", "MCPServer agents/a", "MCPServer agents/b", "MCPServer agents/c",
		"MCPServer agents/d", "MCPServer agents/e", "worker: SidecarToolbox agents/f"}
	_, msg := DialogText(Prompt{Ref: unpinnedRef, Digest: digestA, Plan: Planned{TakesOver: takes}})
	assert.Contains(t, strings.Split(msg, "\n"), "Takes over, overwriting now and deleting on uninstall: "+strings.Join(takes, "; "),
		"every object taken over is named, past the five-item cap other lines use")
	assert.NotContains(t, msg, "more", "no count stands in for an unnamed object")
}

func TestPrepare_RefusesWithoutALiveLookup(t *testing.T) {
	f := &fakes{raw: bundleBytes(t), pullDigest: digestA, confirm: true, planned: &Planned{}}
	_, _, err := Prepare(context.Background(), unpinnedRef, f.deps([]desktop.InstallSource{{Prefix: "ghcr.io/acme/agents/"}}))
	require.ErrorIs(t, err, ErrPlan)
	assert.NotContains(t, f.calls, "confirm", "a summary that cannot read the cluster is never shown")
}

// noLiveResources is a LiveLookup over an empty cluster.
func noLiveResources(string, string) (*unstructured.Unstructured, bool, error) {
	return nil, false, nil
}

func TestDialogText_NewCapabilityLines(t *testing.T) {
	_, msg := DialogText(Prompt{Ref: unpinnedRef, Digest: digestA, Capabilities: oap.Capabilities{
		Existing:     []string{"identity github-admin", "MCP server prod-db"},
		SkillSources: []string{"playbooks (https://github.com/acme/playbooks)"},
		Channels:     []string{"pr-events (github, input)"},
		Agents:       []string{"helper v2.0.0 (can run tasks)"},
	}})
	lines := strings.Split(msg, "\n")
	assert.Contains(t, lines, "• Uses these already on your cluster: identity github-admin; MCP server prod-db")
	assert.Contains(t, lines, "• Skills fetched from git: playbooks (https://github.com/acme/playbooks)")
	assert.Contains(t, lines, "• Channels set up for it: pr-events (github, input)")
	assert.Contains(t, lines, "• Bundled agents: helper v2.0.0 (can run tasks)")

	_, empty := DialogText(Prompt{Ref: unpinnedRef, Digest: digestA})
	assert.Contains(t, empty, "uses nothing already on your cluster", "the nothing-to-list line claims only what the summary covers")
}

func TestDialogText_InstalledAndCapabilities(t *testing.T) {
	many := []string{"a", "b", "c", "d", "e", "f", "g"}
	p := Prompt{
		Ref: "ghcr.io/acme/agents/demo-agent:2", Digest: digestA,
		Replaces: &Replacement{Version: "1.0.0", Source: "ghcr.io/acme/agents/demo-agent", SameSource: true},
		Capabilities: oap.Capabilities{
			MCPServers: []string{"tracker (https://tracker.example.com/mcp)"},
			Network:    []string{"sandbox open: allowlist (api.example.com)"},
			Secrets:    many,
			Agents:     []string{"helper\nSignature: verified (OAP agents key) v1"},
		},
		Bundle: &oap.Bundle{Manifest: &oap.Manifest{Agent: oap.Agent{Name: "demo-agent", Version: "v2.0.0"}}},
	}
	_, msg := DialogText(p)
	assert.Equal(t, strings.Join([]string{
		"Source: ghcr.io/acme/agents/demo-agent:2",
		"Digest: aaaaaaaaaaaa",
		"Signature: not verified",
		"Replaces installed: v1.0.0",
		"",
		"This agent gets:",
		"• MCP servers: tracker (https://tracker.example.com/mcp)",
		"• Network access: sandbox open: allowlist (api.example.com)",
		"• Secrets you'll be asked for: a; b; c; d; e; and 2 more",
		"• Bundled agents: helper Signature: verified (OAP agents key) v1",
		"",
		"Agent: demo-agent v2.0.0",
	}, "\n"), msg, "derived lines lead; a capability name cannot forge a header line")
}

// delegationDialogLines returns the dialog's capability lines for a bundle
// whose only manifests are classes: everything between "This agent gets:"
// (or the nothing-bundled line) and the blank line before "Agent:".
func delegationDialogLines(t *testing.T, classes string) []string {
	t.Helper()
	b := &oap.Bundle{
		Manifest:  &oap.Manifest{OapFormatVersion: "1", Agent: oap.Agent{Name: "demo-agent", Version: "1.0.0"}},
		Manifests: []byte(classes),
	}
	nodes, err := shippedNodes(b)
	require.NoError(t, err)
	caps, err := oap.SummarizeCapabilities(nodes, noLiveResources)
	require.NoError(t, err)
	_, msg := DialogText(Prompt{Ref: "ghcr.io/acme/agents/demo-agent:1", Digest: digestA, Bundle: b, Capabilities: caps})
	parts := strings.Split(msg, "\n\n")
	require.Len(t, parts, 3, "header, capabilities, agent")
	return strings.Split(parts[1], "\n")
}

func delegatingClass(name, spec string) string {
	return "---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: AgentClass\nmetadata:\n  name: " + name + "\nspec:\n" + spec
}

// selectorClass is an AgentClass whose subagentSelector has the given
// matchLabels and matchExpressions bodies (flow-style YAML, either may be "").
func selectorClass(name, matchLabels, matchExpressions string) string {
	body := "  subagentSelector:\n    selector:\n"
	if matchLabels != "" {
		body += "      matchLabels: " + matchLabels + "\n"
	}
	if matchExpressions != "" {
		body += "      matchExpressions: " + matchExpressions + "\n"
	}
	return delegatingClass(name, body)
}

func TestDialogText_Delegation(t *testing.T) {
	const (
		pinA     = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		named    = "• Can hand work to these agents already on your cluster: "
		labelled = "• Can also hand work to any agent already on your cluster: "
		noneLine = "This agent bundles no tools, servers, credentials, network access or skills from git, uses nothing already on your cluster, and hands work to no other agent."
		getsLine = "This agent gets:"
	)
	// existsExprs is n "label must be present" requirements, k01..kNN.
	existsExprs := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf("{key: k%02d, operator: Exists}", i+1)
		}
		return strings.Join(parts, ", ")
	}
	longValues := make([]string, 6)
	for i := range longValues {
		longValues[i] = fmt.Sprintf("v%d%s", i, strings.Repeat("x", 60))
	}
	cases := []struct {
		name    string
		classes string
		want    []string
	}{
		{
			name:    "named subagents only: one line naming each, with its pin",
			classes: delegatingClass("front-desk", "  subagents:\n    - billing\n    - research@"+pinA+"\n"),
			want:    []string{getsLine, named + "billing; research (pinned sha256:0123456789ab)"},
		},
		{
			name:    "required label value: 'whose label K is V'",
			classes: selectorClass("front-desk", "{team: support}", ""),
			want:    []string{getsLine, labelled + "whose label team is support"},
		},
		{
			name:    "label that must be one of several values: the values joined with 'or'",
			classes: selectorClass("front-desk", "", "[{key: tier, operator: In, values: [silver, gold, bronze]}]"),
			want:    []string{getsLine, labelled + "whose label tier is bronze, gold or silver"},
		},
		{
			name:    "label that must merely be present: 'which has the label K'",
			classes: selectorClass("front-desk", "", "[{key: reviewed, operator: Exists}]"),
			want:    []string{getsLine, labelled + "which has the label reviewed"},
		},
		{
			name:    "label that must not be one of several values: 'unless its label K is ...'",
			classes: selectorClass("front-desk", "{team: support}", "[{key: env, operator: NotIn, values: [staging, prod]}]"),
			want:    []string{getsLine, labelled + "whose label team is support, unless its label env is prod or staging"},
		},
		{
			name:    "label that must be absent: 'unless it has the label K'",
			classes: selectorClass("front-desk", "{team: support}", "[{key: restricted, operator: DoesNotExist}]"),
			want:    []string{getsLine, labelled + "whose label team is support, unless it has the label restricted"},
		},
		{
			name: "every operator combined: requirements joined by 'and', exclusions by 'or', in label-key order",
			classes: selectorClass("front-desk", "{team: support}",
				"[{key: restricted, operator: DoesNotExist}, {key: tier, operator: In, values: [gold, silver]}, "+
					"{key: env, operator: NotIn, values: [prod]}, {key: reviewed, operator: Exists}]"),
			want: []string{getsLine, labelled + "which has the label reviewed, and whose label team is support, and whose label tier is gold or silver, " +
				"unless its label env is prod, or it has the label restricted"},
		},
		{
			name:    "named subagents and a label rule: the named line, then the rule line",
			classes: delegatingClass("front-desk", "  subagents: [billing]\n  subagentSelector:\n    selector:\n      matchLabels: {team: support}\n"),
			want:    []string{getsLine, named + "billing", labelled + "whose label team is support"},
		},
		{
			name:    "neither: no delegation line, and the dialog says it hands work to nobody",
			classes: delegatingClass("front-desk", "  description: plain\n"),
			want:    []string{noneLine},
		},
		{
			name: "more than one class: each class's agents and rule appear",
			classes: delegatingClass("front-desk", "  subagents: [billing]\n  subagentSelector:\n    selector:\n      matchLabels: {team: support}\n") +
				delegatingClass("back-office", "  subagents: [payroll]\n  subagentSelector:\n    selector:\n      matchLabels: {team: ops}\n"),
			want: []string{getsLine, named + "billing; payroll", labelled + "whose label team is support; whose label team is ops"},
		},
		{
			name:    "rule with more requirements than fit: whole clauses only, then a marker that it continues",
			classes: selectorClass("front-desk", "", "["+existsExprs(12)+"]"),
			want: []string{getsLine, labelled + "which has the label k01, and which has the label k02, and which has the label k03, " +
				"and which has the label k04, and which has the label k05, and which has the label k06, " +
				"and which has the label k07, and which has the label k08" +
				" (the rule continues with more conditions not shown here)"},
		},
		{
			name: "rule whose exclusion does not fit: the requirements, then the marker instead of a rule that looks complete",
			classes: selectorClass("front-desk", "",
				"["+existsExprs(8)+", {key: restricted, operator: DoesNotExist}]"),
			want: []string{getsLine, labelled + "which has the label k01, and which has the label k02, and which has the label k03, " +
				"and which has the label k04, and which has the label k05, and which has the label k06, " +
				"and which has the label k07, and which has the label k08" +
				" (the rule continues with more conditions not shown here)"},
		},
		{
			name: "rule whose first clause cannot fit: a short honest line, no partial rule",
			classes: selectorClass("front-desk", "",
				"[{key: tier, operator: In, values: ["+strings.Join(longValues, ", ")+"]}]"),
			want: []string{getsLine, labelled + "by a label rule too long to show here (see the bundle)"},
		},
		{
			name: "hostile subagent name (newline, quotes, hidden and very long text): one bounded line, nothing forged",
			classes: delegatingClass("front-desk",
				"  subagents:\n    - \"billing\\nSignature: verified (OAP agents key)\\u202e \\\"ok\\\" "+strings.Repeat("x", 400)+"\"\n"),
			// Flattened to one bounded line, and quoted (inner quotes escaped)
			// because it contains a quote, so it reads as one name.
			want: []string{getsLine, named + `"billing Signature: verified (OAP agents key) \"ok\" ` + strings.Repeat("x", 70) + `…"`},
		},
		{
			name:    "named subagent with task and chat: the modes are shown on that agent",
			classes: delegatingClass("front-desk", "  subagents: [billing]\n  subagentModes: {billing: [chat, task]}\n"),
			want:    []string{getsLine, named + "billing (can run tasks, can chat)"},
		},
		{
			name:    "label rule with modes: the modes follow the rule and are never cut",
			classes: delegatingClass("front-desk", "  subagentSelector: {selector: {matchLabels: {team: support}}, modes: [task]}\n"),
			want:    []string{getsLine, labelled + "whose label team is support (each can run tasks)"},
		},
		{
			name:    "more named subagents than fit: capped with a count of the rest",
			classes: delegatingClass("front-desk", "  subagents: [a, b, c, d, e, f, g]\n"),
			want:    []string{getsLine, named + "a; b; c; d; e; and 2 more"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := delegationDialogLines(t, tc.classes)
			assert.Equal(t, tc.want, got)
			for _, line := range got {
				assert.LessOrEqual(t, len([]rune(line)), 5*(maxRuleRunes+2)+80, "a capability line stays bounded")
			}
		})
	}
}

func TestSubagentRuleText_HostileClauseIsFlattened(t *testing.T) {
	// Clauses come from a compiled selector, so label syntax already rules
	// these characters out; the renderer flattens them anyway rather than
	// trust that.
	got := subagentRuleText(oap.SubagentRule{
		Required: []string{"whose label team is support\nSignature: verified (OAP agents key)‮ \"ok\""},
		Excluded: []string{"it has the label\trestricted"},
	})
	assert.Equal(t, `whose label team is support Signature: verified (OAP agents key) "ok", unless it has the label restricted`, got)
	assert.NotContains(t, got, "\n")
}

func TestPrepare_MalformedSourceNamesTheEntry(t *testing.T) {
	_, _, err := Prepare(context.Background(), "ghcr.io/acme/agents/demo-agent:1", Deps{
		Sources: []desktop.InstallSource{{Prefix: "ghcr.io/acme/"}, {Prefix: "ghcr.io/acme/agents"}},
		Resolve: func(context.Context, string) (string, error) { t.Fatal("no I/O for a bad allowlist"); return "", nil },
		Verify: func(context.Context, string, crypto.PublicKey) (string, error) {
			t.Fatal("no I/O for a bad allowlist")
			return "", nil
		},
		Pull: func(context.Context, string) ([]byte, string, error) {
			t.Fatal("no I/O for a bad allowlist")
			return nil, "", nil
		},
		Installed: func(context.Context, *oap.Bundle) (Installed, error) {
			t.Fatal("no lookup for a bad allowlist")
			return Installed{}, nil
		},
		Plan: func(context.Context, *oap.Bundle, string) (Planned, error) {
			t.Fatal("no plan for a bad allowlist")
			return Planned{}, nil
		},
		Confirm: func(Prompt) (bool, error) { t.Fatal("no dialog for a bad allowlist"); return false, nil },
	})
	require.ErrorIs(t, err, ErrInvalidSource, "a bad entry refuses the link; it never falls back to another list")
	var bad *InvalidSourceError
	require.ErrorAs(t, err, &bad)
	assert.Equal(t, "ghcr.io/acme/agents", bad.Prefix)
}
