package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-logr/logr"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/precondition"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/authzdecision"
	"github.com/authzed/openagentprimitives/pkg/tools/browserpolicy"
	"github.com/authzed/openagentprimitives/pkg/tools/browserschema"
)

// UnattendedSiteGrant is one site an operator declared unattended on a
// BrowserToolbox, together with the slot binding that grants the session
// web_host#act on it and the toolbox that declared it.
type UnattendedSiteGrant struct {
	// Toolbox is the LLM-facing name of the declaring toolbox, and ToolboxRef
	// the BrowserToolbox it resolves from. They go on the audit record: which
	// toolbox's configuration stood in for a person.
	Toolbox    string
	ToolboxRef string
	// Host is the declared site, canonical.
	Host string
	// MarkedBy and MarkedByKind are who marked the site unattended, as the
	// operator's admission webhook recorded it; both empty when not recorded.
	MarkedBy     string
	MarkedByKind string
	// Binding grants the session act on Host.
	Binding authz.SlotBinding
}

// UnattendedBrowserSiteGrants derives the grants an operator's
// BrowserSite.Unattended declaration stands in for a person on.
//
// "Unattended" skips ASKING and nothing else. What may be granted is limited
// here, to exactly what the toolbox declares: an EXPLICIT site
// (Spec.Access.Sites) that sets Unattended, under allowlist mode, on a toolbox
// bound to an identity. An identity-catalog host is never unattended, so
// EffectiveSites is deliberately not read; no caller passes a host in. A
// blocklist toolbox or one with no bound identity is excluded even if a site
// somehow set Unattended under it: the CRD's validation already refuses both
// at admission, and these are the fail-closed backstops if that is ever
// bypassed. A host that does not canonicalize is skipped and logged rather
// than aborting every other grant.
//
// Each binding is shaped exactly as an approved one would be, from the class's
// own web_host slot declaration: the value-transform chain (so the object id
// matches the one the acting tool's Check resolves; a dotted host is not a
// legal SpiceDB object id), the slot's occupancy and rebind (so the grant is
// subject to the same pinning), and its compiled preconditions (so a gated
// instance is not bound past its gate). A class that does not declare the slot
// has no grant relation to write, and derives nothing.
func UnattendedBrowserSiteGrants(toolboxes []spiceboxv1alpha1.ResolvedBrowserToolbox, class *spiceboxv1alpha1.AgentClass) []UnattendedSiteGrant {
	var declared bool
	var occupancy, rebind string
	if class != nil {
		for _, slot := range class.Spec.GetSlots() {
			if slot.ResourceType == browserschema.WebHostType {
				declared, occupancy, rebind = true, slot.Occupancy, slot.Rebind
				break
			}
		}
	}
	var requires []precondition.Rule
	if declared {
		specs, err := boundEntitySpecsForAutofill(class)
		if err != nil {
			// A slot whose preconditions cannot be compiled cannot be shown to
			// hold. Asking a person is the safe reading of that, so nothing is
			// granted here and every site falls back to an approval.
			slog.Info("browser toolbox: the class's slot preconditions did not compile; no unattended grant is derived",
				"class", class.Namespace+"/"+class.Name, "err", err.Error())
			return nil
		}
		for _, spec := range specs {
			if spec.ResourceType == browserschema.WebHostType {
				requires = spec.Requires
			}
		}
	}
	var transforms []string
	if class != nil {
		transforms = SlotTransformsOf(class)[browserschema.WebHostType]
	}

	var out []UnattendedSiteGrant
	for _, rt := range toolboxes {
		var refusal string
		switch {
		case rt.Spec.Access.Mode != browserpolicy.ModeAllowlist:
			refusal = "under a non-allowlist mode"
		case rt.Spec.Access.Identity == "":
			// An unattended grant signs in as the bound identity's login, so
			// without an identity there is nothing to sign in as.
			refusal = "without a bound identity"
		case !declared:
			refusal = "on a class that declares no " + browserschema.WebHostType + " slot"
		}
		for _, site := range rt.Spec.Access.Sites {
			if !site.Unattended {
				continue
			}
			if refusal != "" {
				slog.Info("browser toolbox: unattended site "+refusal+"; refusing the grant",
					"browser", rt.Name, "host", site.Host, "mode", rt.Spec.Access.Mode)
				continue
			}
			host, err := browserpolicy.CanonicalHost(site.Host)
			if err != nil {
				slog.Info("browser toolbox: unattended site's host could not be canonicalized; skipped",
					"browser", rt.Name, "host", site.Host, "err", err.Error())
				continue
			}
			id, err := authz.NewObjectID(host, transforms)
			if err != nil {
				slog.Info("browser toolbox: unattended site's host could not become an object id; skipped",
					"browser", rt.Name, "host", host, "err", err.Error())
				continue
			}
			markedBy, markedByKind := unattendedMarkFor(rt.UnattendedSites, site.Host)
			out = append(out, UnattendedSiteGrant{
				Toolbox:      rt.Name,
				ToolboxRef:   rt.Ref,
				Host:         host,
				MarkedBy:     markedBy,
				MarkedByKind: markedByKind,
				Binding: authz.SlotBinding{
					ResourceType: browserschema.WebHostType,
					ResourceID:   id,
					RawID:        host,
					Permission:   browserschema.ActPermission,
					Requires:     requires,
					Occupancy:    occupancy,
					Rebind:       rebind,
				},
			})
		}
	}
	return out
}

// unattendedMarkFor returns who marked host unattended, from the resolved
// toolbox's record, or empty when nothing recorded it.
func unattendedMarkFor(marks []spiceboxv1alpha1.BrowserUnattendedSiteMark, host string) (by, kind string) {
	for _, m := range marks {
		if m.Host == host {
			return m.MarkedBy, m.MarkedByKind
		}
	}
	return "", ""
}

// UnattendedGrantedBy is the GrantedBy value on the audit record of a grant an
// unattended BrowserToolbox site produced: the declaring toolbox, in the
// session's namespace.
func UnattendedGrantedBy(namespace, toolboxRef string) string {
	return "browsertoolbox:" + namespace + "/" + toolboxRef + "#unattended"
}

// UnattendedGrantDeps are what GrantUnattendedBrowserSites writes through: the
// same memory, relationship writer and session budget a plan-gate approval's
// bind uses.
type UnattendedGrantDeps struct {
	Mem               memory.Memory
	Writer            authz.RelWriter
	Session           authz.SessionRef
	Class             *spiceboxv1alpha1.AgentClass
	SessionExpiration time.Duration
	Logger            logr.Logger
	Now               func() time.Time
}

// GrantUnattendedBrowserSites grants the session act on every site its browser
// toolboxes declare unattended, without asking anyone, and records that it did.
//
// The grant goes through authz.BindApproved with preconditions ENFORCED: the
// function an approved plan phase binds through, with the limits it applies
// (the slot's occupancy and pinning in GrantSlots, the session-scope record
// beside the grant, the session-derived expiry, the slot's preconditions). The
// only thing an unattended declaration removes is the question to a person; it
// is not a second, looser way to write a grant.
//
// Every site granted gets an authorization-decision record naming the toolbox
// whose configuration granted it (GrantedBy). A person's approval is recorded
// with the approver it came from, so the two cannot be mistaken for each
// other, and an auditor can find every grant nobody was asked about. A site the
// slot's precondition held out gets its own record, with the not-granted
// outcome (authzdecision.OutcomeNotGranted), as well as a log line: the auditor
// sees that the declaration was there and why it was not honored, and an
// "allowed" record never stands for a grant that was not made.
//
// The grants are ordinary slot grants: they expire, are revoked and are torn
// down with the session exactly as an approved one is.
//
// DO NOT extend this to clear a plan gate. An unattended site covers access to
// the site and nothing else. A class that requires an approved plan still
// requires one: the plan gate asks for the phase even when every site it names
// was granted here, and that is intended. This function writes no plan-gate
// record and wires no derived approval, and
// TestPlanGateEnforcing_StillAsksForAPhaseWhoseSitesAreAllUnattended
// (pkg/authz/hooks) pins the gate's side of it.
func GrantUnattendedBrowserSites(ctx context.Context, deps UnattendedGrantDeps, toolboxes []spiceboxv1alpha1.ResolvedBrowserToolbox) error {
	grants := UnattendedBrowserSiteGrants(toolboxes, deps.Class)
	if len(grants) == 0 {
		return nil
	}
	if deps.Mem == nil || deps.Writer == nil {
		return fmt.Errorf("unattended browser sites cannot be granted: no memory or no relationship writer is wired")
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	bindings := make([]authz.SlotBinding, 0, len(grants))
	for _, g := range grants {
		bindings = append(bindings, g.Binding)
	}
	scope := memory.Scope{Kind: "session", ID: deps.Session.Namespace + "/" + deps.Session.Name}
	writeCtx := memory.WithSystemApproval(ctx, "browser_unattended")
	bound, err := authz.BindApprovedReportingBound(writeCtx, deps.Mem, scope, deps.Session, deps.Writer, bindings,
		authz.EnforcePreconditions,
		authz.SlotGrantExpiry(now(), deps.SessionExpiration), deps.Logger, now)
	if err != nil {
		return fmt.Errorf("bind unattended browser sites: %w", err)
	}
	// A site whose slot precondition held it out was not granted, so it gets
	// a not-granted record rather than a "granted without a prompt" one: an
	// audit reading an allowed record would look for a grant that does not
	// exist. It still falls back to an approval at its first acting call.
	boundIDs := make(map[string]bool, len(bound))
	for _, b := range bound {
		boundIDs[b.ResourceID.String()] = true
	}
	var recordErrs []error
	for _, g := range grants {
		granted := boundIDs[g.Binding.ResourceID.String()]
		if !granted {
			slog.Info("browser toolbox: unattended site held out by the web_host slot's precondition; not granted, it will ask on its first acting call",
				"session", deps.Session.Namespace+"/"+deps.Session.Name,
				"browser", g.Toolbox, "toolboxRef", g.ToolboxRef, "host", g.Host)
		}
		decision := authzdecision.Decision{
			Outcome:      authzdecision.OutcomeAllowed,
			Subject:      "agentsession:" + deps.Session.Namespace + "/" + deps.Session.Name,
			ResourceType: g.Binding.ResourceType,
			ResourceID:   g.Binding.ResourceID.String(),
			Permission:   g.Binding.Permission,
			GrantedBy:    UnattendedGrantedBy(deps.Session.Namespace, g.ToolboxRef),
			ConfiguredBy: spiceboxv1alpha1.UnattendedMarkNotRecorded,
		}
		if g.MarkedBy != "" {
			decision.ConfiguredBy, decision.ConfiguredByKind = g.MarkedBy, g.MarkedByKind
		}
		marked := "who marked it is not recorded"
		if g.MarkedBy != "" {
			marked = fmt.Sprintf("marked by %s %s", g.MarkedByKind, g.MarkedBy)
		}
		decision.Message = fmt.Sprintf("granted without a prompt: BrowserToolbox %q declares %s unattended (%s)",
			g.ToolboxRef, g.Host, marked)
		if !granted {
			decision.Outcome = authzdecision.OutcomeNotGranted
			decision.Message = fmt.Sprintf("not granted: BrowserToolbox %q declares %s unattended (%s), but the %s slot's precondition held it out; it is asked about on its first acting call",
				g.ToolboxRef, g.Host, marked, g.Binding.ResourceType)
		}
		if err := authzdecision.Record(writeCtx, deps.Mem, scope, "unattended:"+g.ToolboxRef+":"+g.Host, decision); err != nil {
			recordErrs = append(recordErrs, fmt.Errorf("record unattended %s of %s: %w", decision.Outcome, g.Host, err))
		}
	}
	// A grant with no record is a grant an audit cannot find. The grant itself
	// stands (it was correctly made), but the failure is the caller's to surface.
	return errors.Join(recordErrs...)
}

// BrowserSlotActingIdentities names, for every host a resolved browser toolbox
// can reach (EffectiveSites: explicit sites plus any identity-derived ones),
// the bound identity's login that covers it, using the same
// suffix-by-label/exact matching browserpolicy.Match applies to egress. A host
// matched by more than one login keeps the first match; a host matched by none
// is simply absent, and its card line then names no identity.
//
// The result is keyed the way plangate.CardInput.SlotActingIdentities is: by
// the slot's resource type, then by instance. It feeds
// Loop.PlanGateSlotActingIdentities, which is display-only: naming the wrong
// identity on a card would be a readability bug, not an authorization one,
// because no grant reads this map.
func BrowserSlotActingIdentities(toolboxes []spiceboxv1alpha1.ResolvedBrowserToolbox) map[string]map[string]string {
	hosts := map[string]string{}
	for _, rt := range toolboxes {
		for _, site := range rt.EffectiveSites {
			if _, ok := hosts[site.Host]; ok {
				continue
			}
			if label, ok := matchingLoginLabel(rt.Catalog, site.Host); ok {
				hosts[site.Host] = label
			}
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	return map[string]map[string]string{browserschema.WebHostType: hosts}
}

// matchingLoginLabel returns the Label of the first catalog entry whose Hosts
// matches host, using browserpolicy's own equality-or-suffix-by-label rule so
// this never disagrees with what the egress gate itself considers a match.
func matchingLoginLabel(catalog []spiceboxv1alpha1.BrowserLoginRef, host string) (string, bool) {
	for _, login := range catalog {
		if login.Label == "" {
			continue
		}
		for _, h := range login.Hosts {
			if browserpolicy.Match(browserpolicy.Site{Host: h.Host, Exact: h.Exact}, host) {
				return login.Label, true
			}
		}
	}
	return "", false
}
