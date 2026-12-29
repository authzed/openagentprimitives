package runner

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/authzdecision"
	"github.com/authzed/openagentprimitives/pkg/tools/browserschema"
)

// browserActingClass is an AgentClass that declares the web_host slot with the
// given occupancy and publishes the slot's value-transform chain on status, as
// the AgentClass controller does. The chain escapes a dotted host into a legal
// SpiceDB object id.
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

// TestUnattendedBrowserSiteGrants covers C8's required cases: an unattended
// allowlist site (with a bound identity) binds, an attended (Unattended=false)
// site does not, a blocklist toolbox refuses an unattended site even if one
// somehow sets the flag, and -- symmetric with the blocklist backstop -- an
// allowlist toolbox with NO bound identity refuses it too. The CRD's own
// XValidation rule should already prevent both bad combinations from existing;
// these are the defensive fail-closed backstops.
func TestUnattendedBrowserSiteGrants(t *testing.T) {
	cases := []struct {
		name      string
		toolboxes []spiceboxv1alpha1.ResolvedBrowserToolbox
		wantHosts []string
		wantEmpty bool
	}{
		{
			name: "unattended host under allowlist with identity binds (escaped id)",
			toolboxes: []spiceboxv1alpha1.ResolvedBrowserToolbox{{
				Name: "browser",
				Spec: spiceboxv1alpha1.BrowserToolboxSpec{
					Access: spiceboxv1alpha1.BrowserAccess{
						Mode:     "allowlist",
						Identity: "web-creds",
						Sites:    []spiceboxv1alpha1.BrowserSite{{Host: "aa.com", Unattended: true}},
					},
				},
			}},
			// The grant is written on the ESCAPED host (dots are illegal in a
			// SpiceDB object id), not the raw "aa.com".
			wantHosts: []string{"aa=2Ecom"},
		},
		{
			name: "attended (unattended=false) host does not bind",
			toolboxes: []spiceboxv1alpha1.ResolvedBrowserToolbox{{
				Name: "browser",
				Spec: spiceboxv1alpha1.BrowserToolboxSpec{
					Access: spiceboxv1alpha1.BrowserAccess{
						Mode:     "allowlist",
						Identity: "web-creds",
						Sites:    []spiceboxv1alpha1.BrowserSite{{Host: "bb.com"}},
					},
				},
			}},
			wantEmpty: true,
		},
		{
			name: "unattended host under blocklist is refused (defensive)",
			toolboxes: []spiceboxv1alpha1.ResolvedBrowserToolbox{{
				Name: "browser",
				Spec: spiceboxv1alpha1.BrowserToolboxSpec{
					Access: spiceboxv1alpha1.BrowserAccess{
						Mode:     "blocklist",
						Identity: "web-creds",
						Sites:    []spiceboxv1alpha1.BrowserSite{{Host: "aa.com", Unattended: true}},
					},
				},
			}},
			wantEmpty: true,
		},
		{
			name: "unattended host under allowlist WITHOUT identity is refused (defensive)",
			toolboxes: []spiceboxv1alpha1.ResolvedBrowserToolbox{{
				Name: "browser",
				Spec: spiceboxv1alpha1.BrowserToolboxSpec{
					Access: spiceboxv1alpha1.BrowserAccess{
						Mode:  "allowlist",
						Sites: []spiceboxv1alpha1.BrowserSite{{Host: "aa.com", Unattended: true}},
					},
				},
			}},
			wantEmpty: true,
		},
		{
			name: "mixed: one unattended, one attended, in one toolbox",
			toolboxes: []spiceboxv1alpha1.ResolvedBrowserToolbox{{
				Name: "browser",
				Spec: spiceboxv1alpha1.BrowserToolboxSpec{
					Access: spiceboxv1alpha1.BrowserAccess{
						Mode:     "allowlist",
						Identity: "web-creds",
						Sites: []spiceboxv1alpha1.BrowserSite{
							{Host: "aa.com", Unattended: true},
							{Host: "bb.com"},
						},
					},
				},
			}},
			wantHosts: []string{"aa=2Ecom"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UnattendedBrowserSiteGrants(tc.toolboxes, browserActingClass("multi"))
			if tc.wantEmpty {
				assert.Empty(t, got)
				return
			}
			require.Len(t, got, len(tc.wantHosts))
			for i, h := range tc.wantHosts {
				assert.Equal(t, "web_host", got[i].Binding.ResourceType)
				assert.Equal(t, "act", got[i].Binding.Permission)
				assert.Equal(t, h, got[i].Binding.ResourceID.String())
				assert.Equal(t, "browser", got[i].Toolbox, "the grant names the toolbox that declared it")
			}
		})
	}
}

// TestUnattendedBrowserSiteGrants_IgnoresEffectiveSites proves Unattended is
// read only from the EXPLICIT spec sites, never from identity-derived
// EffectiveSites entries -- an identity-catalog host is never unattended, so
// even an EffectiveSites entry that happens to carry the same host as an
// unattended explicit site must not cause a double count, and an
// EffectiveSites-only host (Source "identity", no matching explicit site)
// must never bind.
func TestUnattendedBrowserSiteGrants_IgnoresEffectiveSites(t *testing.T) {
	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode:     "allowlist",
				Identity: "web-creds",
				Sites:    []spiceboxv1alpha1.BrowserSite{{Host: "aa.com", Unattended: true}},
			},
		},
		EffectiveSites: []spiceboxv1alpha1.BrowserEffectiveSite{
			{Host: "aa.com", Source: "explicit"},
			{Host: "identity-only.com", Source: "identity"},
		},
	}}
	got := UnattendedBrowserSiteGrants(toolboxes, browserActingClass("multi"))
	require.Len(t, got, 1, "an identity-derived host is outside what the toolbox declares unattended")
	assert.Equal(t, "aa=2Ecom", got[0].Binding.ResourceID.String(), "the grant is written on the escaped host")
	assert.Equal(t, "aa.com", got[0].Host)
}

// An unattended grant is shaped by the class's own slot declaration, exactly as
// an approved one is: it carries the slot's occupancy and rebind, so GrantSlots
// applies the same pinning to it. A class that does not declare the slot has no
// grant relation to write, and derives nothing rather than something unpinned.
func TestUnattendedBrowserSiteGrants_FollowTheClassSlotDeclaration(t *testing.T) {
	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser", Ref: "web",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode:     "allowlist",
				Identity: "web-creds",
				Sites: []spiceboxv1alpha1.BrowserSite{
					{Host: "aa.com", Unattended: true},
					{Host: "bb.com", Unattended: true},
				},
			},
		},
	}}

	t.Run("a multi-occupancy slot: every declared site, each its own grant", func(t *testing.T) {
		got := UnattendedBrowserSiteGrants(toolboxes, browserActingClass("multi"))
		require.Len(t, got, 2, "several sites may be granted at once and they add up")
		for _, g := range got {
			assert.Equal(t, "multi", g.Binding.Occupancy)
			assert.Equal(t, "web", g.ToolboxRef)
		}
		assert.NotEqual(t, got[0].Binding.ResourceID, got[1].Binding.ResourceID, "each site is its own instance")
	})

	t.Run("a single-occupancy slot: the declaration is carried, not overridden", func(t *testing.T) {
		got := UnattendedBrowserSiteGrants(toolboxes, browserActingClass(""))
		require.Len(t, got, 2)
		for _, g := range got {
			assert.Empty(t, g.Binding.Occupancy, "an unset occupancy is single to GrantSlots, which then refuses a second site")
		}
	})

	t.Run("a class that declares no web_host slot derives nothing", func(t *testing.T) {
		assert.Empty(t, UnattendedBrowserSiteGrants(toolboxes, &spiceboxv1alpha1.AgentClass{}))
		assert.Empty(t, UnattendedBrowserSiteGrants(toolboxes, nil))
	})
}

// TestBrowserSlotActingIdentities covers the card-display matching: an
// EffectiveSite host whose host matches a catalog login's Hosts pattern
// (suffix-by-label or exact) resolves to that login's Label; a host with no
// match is simply absent.
func TestBrowserSlotActingIdentities(t *testing.T) {
	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser",
		EffectiveSites: []spiceboxv1alpha1.BrowserEffectiveSite{
			{Host: "aa.com"},
			{Host: "sub.bb.com"},
			{Host: "cc.com"},
		},
		Catalog: []spiceboxv1alpha1.BrowserLoginRef{
			{ID: "l1", Label: "Acme SSO", Hosts: []spiceboxv1alpha1.BrowserLoginHost{{Host: "aa.com"}}},
			{ID: "l2", Label: "Beta Portal", Hosts: []spiceboxv1alpha1.BrowserLoginHost{{Host: "bb.com"}}},
		},
	}}
	got := BrowserSlotActingIdentities(toolboxes)[browserschema.WebHostType]
	assert.Equal(t, "Acme SSO", got["aa.com"])
	assert.Equal(t, "Beta Portal", got["sub.bb.com"], "non-exact login host matches a subdomain, mirroring browserpolicy.Match")
	_, ok := got["cc.com"]
	assert.False(t, ok, "a host with no matching login must be absent, not a guessed label")
	assert.Nil(t, BrowserSlotActingIdentities(nil), "no toolbox, no entry for the type at all")
}

// recordingRelWriter records every relationship written, standing in for
// SpiceDB where only what was written matters.
type recordingRelWriter struct{ written []authz.Relation }

func (w *recordingRelWriter) WriteRelationships(_ context.Context, rels []authz.Relation) error {
	w.written = append(w.written, rels...)
	return nil
}

func (w *recordingRelWriter) DeleteRelationships(context.Context, []authz.Relation) error { return nil }

// TestUnattendedBrowserSiteGrants_LiteralHostOnly: a non-exact unattended
// example.com grants example.com and nothing else. www.example.com, which the
// site's suffix match lets the browser reach, gets no grant and is asked about.
func TestUnattendedBrowserSiteGrants_LiteralHostOnly(t *testing.T) {
	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser", Ref: "web",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{Access: spiceboxv1alpha1.BrowserAccess{
			Mode:     "allowlist",
			Identity: "web-creds",
			Sites:    []spiceboxv1alpha1.BrowserSite{{Host: "example.com", Unattended: true}},
		}},
	}}
	w := &recordingRelWriter{}
	require.NoError(t, GrantUnattendedBrowserSites(context.Background(), UnattendedGrantDeps{
		Mem: memory.NewLocal(inmem.NewBackend()), Writer: w,
		Session: authz.SessionRef{Namespace: "ns", Name: "s1"}, Class: browserActingClass("multi"),
		SessionExpiration: time.Hour, Logger: logr.Discard(),
	}, toolboxes))

	var granted []string
	for _, r := range w.written {
		if r.ResourceType == browserschema.WebHostType {
			granted = append(granted, r.ResourceID)
		}
	}
	assert.Equal(t, []string{"example=2Ecom"}, granted, "the literal host is granted")
	assert.NotContains(t, granted, "www=2Eexample=2Ecom", "www.example.com is not granted for an unattended example.com")
}

// TestGrantUnattendedBrowserSites_RecordsOnlyTheSitesItGranted: the web_host
// slot's precondition holds out one of two unattended sites. Only the other is
// granted and recorded as allowed; the held-out site gets a not-granted record
// of its own, so the audit shows the declaration was seen and not honored, and
// never an allowed record for a grant that does not exist.
func TestGrantUnattendedBrowserSites_RecordsOnlyTheSitesItGranted(t *testing.T) {
	class := browserActingClass("multi")
	class.Spec.Authz.Slots[0].Requires = []spiceboxv1alpha1.SlotPrecondition{{CEL: `slot.resourceID.startsWith("app")`}}
	toolboxes := []spiceboxv1alpha1.ResolvedBrowserToolbox{{
		Name: "browser", Ref: "web",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{Access: spiceboxv1alpha1.BrowserAccess{
			Mode:     "allowlist",
			Identity: "web-creds",
			Sites: []spiceboxv1alpha1.BrowserSite{
				{Host: "app.example.com", Unattended: true},
				{Host: "billing.example.com", Unattended: true},
			},
		}},
	}}
	sess := authz.SessionRef{Namespace: "ns", Name: "s1"}
	mem := memory.NewLocal(inmem.NewBackend())
	w := &recordingRelWriter{}

	require.NoError(t, GrantUnattendedBrowserSites(context.Background(), UnattendedGrantDeps{
		Mem: mem, Writer: w, Session: sess, Class: class,
		SessionExpiration: time.Hour, Logger: logr.Discard(),
	}, toolboxes))

	var granted []string
	for _, r := range w.written {
		if r.ResourceType == browserschema.WebHostType {
			granted = append(granted, r.ResourceID)
		}
	}
	assert.Equal(t, []string{"app=2Eexample=2Ecom"}, granted, "only the site whose precondition held is granted")

	res, err := mem.Query(memory.WithSystemApproval(context.Background(), "test"), memory.Query{
		Scope: memory.Scope{Kind: "session", ID: "ns/s1"},
		Kinds: []string{authzdecision.KindName},
	})
	require.NoError(t, err)
	byOutcome := map[string][]authzdecision.Decision{}
	for _, e := range res.Entries {
		var d authzdecision.Decision
		require.NoError(t, json.Unmarshal(e.Content, &d))
		byOutcome[d.Outcome] = append(byOutcome[d.Outcome], d)
	}
	require.Len(t, byOutcome[authzdecision.OutcomeAllowed], 1, "only the granted site is recorded as granted")
	assert.Equal(t, "app=2Eexample=2Ecom", byOutcome[authzdecision.OutcomeAllowed][0].ResourceID)

	require.Len(t, byOutcome[authzdecision.OutcomeNotGranted], 1, "the held-out site gets a not-granted record")
	held := byOutcome[authzdecision.OutcomeNotGranted][0]
	assert.Equal(t, "billing=2Eexample=2Ecom", held.ResourceID)
	assert.Equal(t, browserschema.WebHostType, held.ResourceType)
	assert.Equal(t, "act", held.Permission)
	assert.Equal(t, UnattendedGrantedBy("ns", "web"), held.GrantedBy, "it names the toolbox that declared it")
	assert.Contains(t, held.Message, "not granted")
	assert.Contains(t, held.Message, "precondition")
	assert.Empty(t, byOutcome[authzdecision.OutcomeDenied], "a held-out declaration is not a denial")
}
