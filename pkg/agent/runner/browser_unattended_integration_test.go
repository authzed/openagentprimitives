//go:build integration

// pkg/agent/runner/browser_unattended_integration_test.go
//
// Proves the unattended browser grant end to end against a REAL SpiceDB, with
// REAL DOTTED hostnames: a ResolvedBrowserToolbox that declares some sites
// unattended has exactly those sites granted, through the bind an approved plan
// phase uses, with no person asked; the grant is recorded as a decision that
// names the toolbox; nothing outside the declared list is granted; and the
// grant is revoked the way an approved one is.
//
// A bare dotted hostname is NOT a legal SpiceDB object id (SpiceDB's charset is
// [a-zA-Z0-9_/\-=|+] -- "." is not in it), so the grant must be written on the
// class's published web_host chain (spicedb_escape): "app=2Eexample=2Ecom", the
// identical id the acting tool's Check resolves. Drop that chain and the write
// here is rejected with "object_id: does not match regex pattern".
package runner_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/spicedb"
	"github.com/authzed/openagentprimitives/pkg/authz/spicedb/toolcheck"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/authzdecision"
	"github.com/authzed/openagentprimitives/pkg/tools/browserschema"
	"github.com/authzed/openagentprimitives/test/testspicedb"
)

// webHostComposedFragment is the web_host definition as ComposeSlots emits it
// for a declared web_host#act slot -- the same fixture
// pkg/authz/spicedb/web_host_slot_integration_test.go uses, duplicated here
// rather than imported because it is a small schema literal, not a function,
// and the two tests belong to different packages.
const webHostComposedFragment = `
definition web_host {
    relation slot_grant_act: agentsession with expiration
    relation slot_pin: agentsession
    relation owner: user
    permission act = slot_grant_act + slot_grant_act->interact + owner
}
`

// browserActingClass is an AgentClass that declares the web_host slot with the
// given occupancy and publishes the slot's value-transform chain on status, as
// the AgentClass controller does.
func browserActingClass(occupancy string) *spiceboxv1alpha1.AgentClass {
	return &spiceboxv1alpha1.AgentClass{
		Spec: spiceboxv1alpha1.AgentClassSpec{Authz: &spiceboxv1alpha1.AuthzBlock{
			Slots: []spiceboxv1alpha1.AuthzSlot{{
				ResourceType: browserschema.WebHostType,
				Permission:   browserschema.ActPermission,
				Occupancy:    occupancy,
			}},
		}},
		Status: spiceboxv1alpha1.AgentClassStatus{
			ResolvedSlots: []spiceboxv1alpha1.ResolvedSlot{{
				ResourceType:    browserschema.WebHostType,
				ValueTransforms: browserschema.WebHostValueTransforms(),
			}},
		},
	}
}

// unattendedDeps wires GrantUnattendedBrowserSites to the real SpiceDB client
// and an in-memory audit store the test can read back.
func unattendedDeps(c *spicedb.Client, mem memory.Memory, sess authz.SessionRef, class *spiceboxv1alpha1.AgentClass) runner.UnattendedGrantDeps {
	return runner.UnattendedGrantDeps{
		Mem:               mem,
		Writer:            c.Relations(),
		Session:           sess,
		Class:             class,
		SessionExpiration: time.Hour,
		Logger:            logr.Discard(),
	}
}

// actAllowed runs the acting tool's real external check for host.
func actAllowed(ctx context.Context, c *spicedb.Client, sess authz.SessionRef, host string) authz.Outcome {
	return toolcheck.Checker{Cli: c}.CheckToolCall(ctx, actPerm(), authz.Inputs{
		Subject:           "u-1",
		Args:              map[string]any{"host": host},
		AgentSessionRef:   sess.Namespace + "/" + sess.Name,
		SlotResourceTypes: []string{browserschema.WebHostType},
	}).Outcome
}

// unattendedDecisions returns every authorization-decision record in the
// session's audit scope.
func unattendedDecisions(t *testing.T, mem memory.Memory, sess authz.SessionRef) []authzdecision.Decision {
	t.Helper()
	res, err := mem.Query(memory.WithSystemApproval(context.Background(), "test"), memory.Query{
		Scope: memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name},
		Kinds: []string{authzdecision.KindName},
	})
	require.NoError(t, err)
	out := make([]authzdecision.Decision, 0, len(res.Entries))
	for _, e := range res.Entries {
		var d authzdecision.Decision
		require.NoError(t, json.Unmarshal(e.Content, &d))
		out = append(out, d)
	}
	return out
}

// actPerm is the acting tool's External web_host#act check, including the
// spicedb_escape chain the tool's Permission() now carries -- so the check path
// resolves the SAME escaped object id the grant was written on.
func actPerm() authz.Permission {
	return authz.Permission{
		StateImpact: authz.External,
		Check: &authz.PermissionCheck{
			ResourceType:         browserschema.WebHostType,
			Permission:           browserschema.ActPermission,
			ResourceIDTemplate:   "{host}",
			ResourceIDTransforms: browserschema.WebHostValueTransforms(),
		},
	}
}

func TestIntegration_UnattendedBrowserGrant_RealSpiceDB(t *testing.T) {
	endpoint := testspicedb.Endpoint(t)
	token := testspicedb.UniqueToken(t)
	testspicedb.WriteSchemaWithExtra(t, endpoint, token, webHostComposedFragment)
	c, err := spicedb.NewClient(endpoint, token, true)
	require.NoError(t, err, "NewClient")
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const ns, sessName = "ns", "s1"
	const unattendedHost = "app.example.com"        // declared unattended: must bind
	const secondUnattended = "billing.example.com"  // also declared: several add up
	const attendedHost = "portal.example.com"       // declared, attended: must NOT bind
	const identityHost = "sso.example.com"          // identity-derived only: must NOT bind
	const undeclaredHost = "elsewhere.example.org"  // not declared at all: must NOT bind
	const escapedUnattended = "app=2Eexample=2Ecom" // what spicedb_escape produces
	sess := authz.SessionRef{Namespace: ns, Name: sessName}
	t.Cleanup(func() { _ = c.DeleteSlotGrants(context.Background(), ns, sessName) })

	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser", Ref: "web",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode: "allowlist",
				Sites: []spiceboxv1alpha1.BrowserSite{
					{Host: unattendedHost, Unattended: true},
					{Host: secondUnattended, Unattended: true},
					{Host: attendedHost},
				},
				Identity: "id1",
			},
		},
		// As the session reconciler resolves it from the toolbox's admission
		// record: one site marked by a person, one marked before the record
		// existed.
		UnattendedSites: []spiceboxv1alpha1.BrowserUnattendedSiteMark{
			{Host: secondUnattended},
			{Host: unattendedHost, MarkedBy: "alice@example.com", MarkedByKind: spiceboxv1alpha1.UnattendedMarkedByUser},
		},
		EffectiveSites: []spiceboxv1alpha1.BrowserEffectiveSite{
			{Host: unattendedHost, Source: "explicit"},
			{Host: secondUnattended, Source: "explicit"},
			{Host: attendedHost, Source: "explicit"},
			{Host: identityHost, Source: "identity"},
		},
	}}
	mem := memory.NewLocal(inmem.NewBackend())
	class := browserActingClass("multi")

	grants := runner.UnattendedBrowserSiteGrants(toolboxes, class)
	require.Len(t, grants, 2, "only the sites declared unattended derive a grant")
	// By VALUE: the grant must be written on the escaped id, so a regression to a
	// raw dotted id is caught here rather than only by the write failing.
	assert.Equal(t, escapedUnattended, grants[0].Binding.ResourceID.String(),
		"the grant must be written on the spicedb_escaped host, not the raw dotted one")

	require.NoError(t, runner.GrantUnattendedBrowserSites(ctx, unattendedDeps(c, mem, sess, class), toolboxes))

	// Both declared sites are granted, each on its own instance: a web host is a
	// multi-instance resource, and a second site adds to the first.
	assert.Equal(t, authz.OutcomeAllowed, actAllowed(ctx, c, sess, unattendedHost),
		"a site declared unattended is permitted with nobody asked")
	assert.Equal(t, authz.OutcomeAllowed, actAllowed(ctx, c, sess, secondUnattended),
		"a second declared site is granted too, alongside the first")

	// Nothing outside the declared list is granted: not an attended site, not a
	// host that reaches the browser only through the identity's catalog, not a
	// host the toolbox never names.
	for _, host := range []string{attendedHost, identityHost, undeclaredHost} {
		assert.Equal(t, authz.OutcomeDenied, actAllowed(ctx, c, sess, host),
			"%s is outside what the toolbox declares unattended and must get no grant", host)
	}
	// The grant is for the literal host. A subdomain the non-exact site still
	// lets the browser reach is asked about, not granted.
	assert.Equal(t, authz.OutcomeDenied, actAllowed(ctx, c, sess, "www."+unattendedHost),
		"a subdomain of an unattended site is not granted")

	// The audit trail says these were granted without a prompt, and by which
	// toolbox. A person's approval never carries GrantedBy, so the two cannot be
	// mistaken for each other.
	decisions := unattendedDecisions(t, mem, sess)
	require.Len(t, decisions, 2, "one decision record per site granted")
	recorded := map[string]authzdecision.Decision{}
	for _, d := range decisions {
		recorded[d.ResourceID] = d
	}
	d, ok := recorded[escapedUnattended]
	require.True(t, ok, "the grant on %s is recorded", unattendedHost)
	assert.Equal(t, authzdecision.OutcomeAllowed, d.Outcome)
	assert.Equal(t, "web_host", d.ResourceType)
	assert.Equal(t, "act", d.Permission)
	assert.Equal(t, "browsertoolbox:ns/web#unattended", d.GrantedBy, "the record names the toolbox whose setting granted it")
	assert.Equal(t, runner.UnattendedGrantedBy(ns, "web"), d.GrantedBy)
	assert.Contains(t, d.Message, "without a prompt")
	assert.Contains(t, d.Message, unattendedHost)
	assert.Equal(t, "alice@example.com", d.ConfiguredBy, "the record names the person who marked the site")
	assert.Equal(t, spiceboxv1alpha1.UnattendedMarkedByUser, d.ConfiguredByKind)

	// A site marked before the record existed says so, rather than guessing.
	unrecorded, ok := recorded["billing=2Eexample=2Ecom"]
	require.True(t, ok, "the grant on %s is recorded", secondUnattended)
	assert.Equal(t, spiceboxv1alpha1.UnattendedMarkNotRecorded, unrecorded.ConfiguredBy)
	assert.Empty(t, unrecorded.ConfiguredByKind)
	assert.Contains(t, unrecorded.Message, "who marked it is not recorded")
	assert.Contains(t, d.Message, "marked by user alice@example.com")

	// Revocation works as it does for an approved grant: the same teardown
	// removes it, and the site is denied again.
	require.NoError(t, c.DeleteSlotGrants(ctx, ns, sessName), "revoke the session's slot grants")
	assert.Equal(t, authz.OutcomeDenied, actAllowed(ctx, c, sess, unattendedHost),
		"a revoked unattended grant no longer permits acting")
	assert.Equal(t, authz.OutcomeDenied, actAllowed(ctx, c, sess, secondUnattended))
}

// An unattended grant is subject to the slot's own limits, because it goes
// through the same grant function. A class whose web_host slot is
// single-occupancy commits the session to ONE host: two sites declared
// unattended cannot both be bound, and the bind is refused rather than one of
// them being quietly dropped or the pin being bypassed.
func TestIntegration_UnattendedBrowserGrant_RespectsSlotOccupancy(t *testing.T) {
	endpoint := testspicedb.Endpoint(t)
	token := testspicedb.UniqueToken(t)
	testspicedb.WriteSchemaWithExtra(t, endpoint, token, webHostComposedFragment)
	c, err := spicedb.NewClient(endpoint, token, true)
	require.NoError(t, err, "NewClient")
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const ns, sessName = "ns", "s3"
	sess := authz.SessionRef{Namespace: ns, Name: sessName}
	t.Cleanup(func() { _ = c.DeleteSlotGrants(context.Background(), ns, sessName) })

	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser", Ref: "web",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode:     "allowlist",
				Identity: "id1",
				Sites: []spiceboxv1alpha1.BrowserSite{
					{Host: "app.example.com", Unattended: true},
					{Host: "billing.example.com", Unattended: true},
				},
			},
		},
	}}
	mem := memory.NewLocal(inmem.NewBackend())

	err = runner.GrantUnattendedBrowserSites(ctx, unattendedDeps(c, mem, sess, browserActingClass("single")), toolboxes)
	require.Error(t, err, "two sites cannot occupy a single-occupancy slot")
	assert.ErrorIs(t, err, authz.ErrSlotPinned)

	for _, host := range []string{"app.example.com", "billing.example.com"} {
		assert.Equal(t, authz.OutcomeDenied, actAllowed(ctx, c, sess, host),
			"a refused bind grants neither site")
	}
	assert.Empty(t, unattendedDecisions(t, mem, sess), "nothing was granted, so nothing is recorded as granted")
}

// TestIntegration_UnattendedBrowserGrant_BlocklistRefusesEvenAgainstRealSpiceDB
// is the defensive backstop's own proof: UnattendedBrowserSiteGrants
// refuses a blocklist toolbox's unattended site (the CRD's own XValidation
// rule should already make this combination unreachable; this proves the
// derivation does not ALSO need that rule to hold -- it writes nothing of its
// own accord), so no grant ever reaches SpiceDB and the host stays denied.
func TestIntegration_UnattendedBrowserGrant_BlocklistRefusesEvenAgainstRealSpiceDB(t *testing.T) {
	endpoint := testspicedb.Endpoint(t)
	token := testspicedb.UniqueToken(t)
	testspicedb.WriteSchemaWithExtra(t, endpoint, token, webHostComposedFragment)
	c, err := spicedb.NewClient(endpoint, token, true)
	require.NoError(t, err, "NewClient")
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const ns, sessName = "ns", "s2"
	sess := authz.SessionRef{Namespace: ns, Name: sessName}
	t.Cleanup(func() { _ = c.DeleteSlotGrants(context.Background(), ns, sessName) })

	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode:  "blocklist",
				Sites: []spiceboxv1alpha1.BrowserSite{{Host: "app.example.com", Unattended: true}},
			},
		},
	}}

	class := browserActingClass("multi")
	require.Empty(t, runner.UnattendedBrowserSiteGrants(toolboxes, class),
		"a blocklist toolbox must derive no grant even when a site sets unattended")

	mem := memory.NewLocal(inmem.NewBackend())
	require.NoError(t, runner.GrantUnattendedBrowserSites(ctx, unattendedDeps(c, mem, sess, class), toolboxes),
		"nothing to grant is not an error")

	assert.Equal(t, authz.OutcomeDenied, actAllowed(ctx, c, sess, "app.example.com"),
		"a blocklist toolbox's unattended site must never be granted")
	assert.Empty(t, unattendedDecisions(t, mem, sess))
}
