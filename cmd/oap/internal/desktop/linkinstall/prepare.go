// Package linkinstall is the platform-neutral core between "an oap:// install
// link arrived" and "the user approved these exact bytes". Ordering is the
// security property: the allowlist is checked with zero I/O, the ref is then
// verified (pinned sources) or resolved (others) to a digest, the pull is by
// that digest, and the dialog is shown only for bytes whose digest matches.
package linkinstall

import (
	"cmp"
	"context"
	"crypto"
	"errors"
	"fmt"
	"strings"

	"github.com/Masterminds/semver/v3"
	"oras.land/oras-go/v2/registry"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/oci"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/trustedkeys"
)

var (
	// ErrNotAllowed means the ref is outside every configured install source.
	ErrNotAllowed = errors.New("ref is not under an allowed install source")
	// ErrCancelled means the user declined the confirmation dialog.
	ErrCancelled = errors.New("install cancelled by user")
	// ErrDigestMismatch means the pulled content is not the verified/resolved
	// digest, or a ref that names a digest resolved to a different one.
	ErrDigestMismatch = errors.New("pulled digest differs from the verified digest")
	// ErrInvalidSource means a configured install source is malformed, so
	// the allowlist itself cannot be evaluated and no link is installed: a
	// bad list is never read as "use the default". The error is an
	// *InvalidSourceError naming the entry.
	ErrInvalidSource = errors.New("invalid install source")
	// ErrInvalidRef means the link's ref is not a usable OCI reference.
	ErrInvalidRef = errors.New("invalid OCI reference")
	// ErrTrustedKey means the embedded signing key could not be loaded.
	ErrTrustedKey = errors.New("trusted signing key unavailable")
	// ErrConfirmFailed means the approval dialog could not be shown; nothing
	// was approved, but the user did not decline either.
	ErrConfirmFailed = errors.New("install approval dialog failed")
	// ErrDowngrade means the link's bundle is an older version of an agent
	// already installed. A link never downgrades: a signed old release with a
	// known flaw is still signed, so a rollback has to be deliberate.
	ErrDowngrade = errors.New("link would downgrade an installed agent")
	// ErrInstalledLookup means the installed version could not be read, so
	// the downgrade check could not run.
	ErrInstalledLookup = errors.New("read the installed agent version")
	// ErrUnreadableBundle means the bundle's contents could not be summarized
	// for the approval dialog.
	ErrUnreadableBundle = errors.New("summarize the agent bundle")
	// ErrPlan means the install could not be worked out ahead of the dialog
	// (a required question without a default, a conflict, a cluster read
	// that failed). Nothing is shown and nothing is installed.
	ErrPlan = errors.New("plan the install")
)

// NotAllowedError is ErrNotAllowed, saying how the answer was reached.
//
// RefParsed is true when the ref was matched against at least one configured
// install source, which parses it as a registry reference. With no source
// configured, the allowlist covers nothing and answers without looking at the
// ref, so it is false: the ref is then exactly what the link carried, which is
// whatever a web page put there. A caller that shows the ref reads this rather
// than inferring it from the order Prepare does things in.
type NotAllowedError struct {
	RefParsed bool
}

func (e *NotAllowedError) Error() string { return ErrNotAllowed.Error() }

func (e *NotAllowedError) Unwrap() error { return ErrNotAllowed }

// InvalidSourceError is a malformed install-source entry, by prefix as
// stored, so the refusal can say which entry to fix. It is ErrInvalidSource.
type InvalidSourceError struct {
	Prefix string
	Err    error
}

func (e *InvalidSourceError) Error() string {
	return fmt.Sprintf("%s %q: %v", ErrInvalidSource, e.Prefix, e.Err)
}

func (e *InvalidSourceError) Unwrap() []error { return []error{ErrInvalidSource, e.Err} }

// Prompt is what the user is asked to approve.
type Prompt struct {
	Ref, Digest string
	Verified    bool
	Bundle      *oap.Bundle
	// Capabilities is what the planned install would grant its agents,
	// summarized from Plan's CRs: the ones Execute applies.
	Capabilities oap.Capabilities
	// Replaces describes the installed agent this would replace; nil when
	// none is installed.
	Replaces *Replacement
	// Plan is the install the user approves. The caller executes exactly
	// this plan, so what was shown is what is installed.
	Plan Planned
}

// Replacement is the installed agent an install link would replace.
type Replacement struct {
	// Version is its recorded agent.version, or "" when none is recorded or
	// the recorded one is not a semantic version (so it cannot be ordered).
	Version string
	// Source is the repository it was installed from, or "" when none is
	// recorded (a file install, or an agent applied by hand).
	Source string
	// SameSource is true when Source is the link's own repository. Only then
	// is it the same agent, and only then is a downgrade refused.
	SameSource bool
}

// Installed is what Deps.Installed reports about an agent already installed.
type Installed struct {
	// Found is false when no agent of that name is installed.
	Found bool
	// Version is the installed bundle's agent.version; may be empty.
	Version string
	// Source is the OCI reference it was installed from; empty when it was
	// installed from a file or by hand.
	Source string
}

// Planned is an install worked out, without changing the cluster, before the
// approval dialog: the CRs each agent will get, after every question default
// and suggestion, and the objects it would take over.
type Planned struct {
	// Nodes are the planned CRs, as oap.SummarizeCapabilities reads them.
	Nodes []oap.SummaryNode
	// TakesOver names objects already on the cluster the install would adopt
	// (overwrite now, delete on uninstall), as "Kind/name". Never a Secret:
	// an install link refuses to take one over (its data would be
	// overwritten), so the caller refuses such a plan instead. The dialog
	// lists every entry, uncapped, so nothing taken over goes unnamed.
	TakesOver []string
	// Lookup reads what the agent gets from the cluster rather than the
	// bundle (a kept shared resource, an existing sandbox class); the summary
	// uses it so it shows live settings. Required.
	Lookup oap.LiveLookup
	// Install is the caller's executable plan, handed back untouched.
	Install any
}

// Deps are the side-effecting collaborators, injected so Prepare is testable
// and platform-neutral.
type Deps struct {
	Sources []desktop.InstallSource
	Resolve func(ctx context.Context, ref string) (string, error)
	Verify  func(ctx context.Context, ref string, pub crypto.PublicKey) (string, error)
	Pull    func(ctx context.Context, pinnedRef string) ([]byte, string, error)
	// Installed reports the already-installed copy of the bundle's agent, if
	// any. An error refuses the link: the downgrade check could not run.
	Installed func(ctx context.Context, b *oap.Bundle) (Installed, error)
	// Plan works out the install of b (from ref at digest) without changing
	// the cluster. The dialog summarizes its CRs, and the approved Planned is
	// returned for the caller to execute, so the two cannot drift.
	Plan func(ctx context.Context, b *oap.Bundle, digest string) (Planned, error)
	// Confirm asks the user to approve p. A non-nil error means the dialog
	// itself failed (approved is then ignored); it is not a decline.
	Confirm func(Prompt) (approved bool, err error)
}

// Prepare fetches and gets approval for ref, returning the approved bundle
// bytes. Every refusal wraps a sentinel or the underlying error and names ref.
func Prepare(ctx context.Context, ref string, d Deps) ([]byte, Prompt, error) {
	if d.Resolve == nil || d.Verify == nil || d.Pull == nil || d.Installed == nil || d.Plan == nil || d.Confirm == nil {
		return nil, Prompt{}, fmt.Errorf("install %q: misconfigured dependencies (nil Resolve/Verify/Pull/Installed/Plan/Confirm)", ref)
	}
	// Validate every source first, so a remaining AllowedSource error is
	// about the ref and each failure can be reported as what it is.
	for _, src := range d.Sources {
		if err := oci.ValidatePrefix(src.Prefix); err != nil {
			return nil, Prompt{}, fmt.Errorf("install source check for %q: %w", ref, &InvalidSourceError{Prefix: src.Prefix, Err: err})
		}
	}
	_, ok, err := desktop.AllowedSource(d.Sources, ref)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("install source check for %q: %w: %w", ref, ErrInvalidRef, err)
	}
	if !ok {
		return nil, Prompt{}, fmt.Errorf("%q: %w", ref, &NotAllowedError{RefParsed: len(d.Sources) > 0})
	}

	// Any error from RequiredKey is a refusal, even if it also reported pinned.
	pub, pinned, err := trustedkeys.RequiredKey(ref)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("trusted key lookup for %q: %w: %w", ref, ErrTrustedKey, err)
	}

	var digest string
	if pinned {
		digest, err = d.Verify(ctx, ref, pub)
		if err != nil {
			return nil, Prompt{}, fmt.Errorf("verify %q: %w", ref, err)
		}
	} else {
		digest, err = d.Resolve(ctx, ref)
		if err != nil {
			return nil, Prompt{}, fmt.Errorf("resolve %q: %w", ref, err)
		}
	}

	// A ref that already names a digest must resolve to exactly that digest;
	// otherwise the bytes approved would not be the bytes the link named.
	if named, ok := namedDigest(ref); ok && named != digest {
		return nil, Prompt{}, fmt.Errorf("%q: names %s but resolved to %s: %w", ref, named, digest, ErrDigestMismatch)
	}

	pinnedRef, err := oci.PinnedRef(ref, digest)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("pin %q: %w", ref, err)
	}
	raw, pulled, err := d.Pull(ctx, pinnedRef)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("pull %q: %w", ref, err)
	}
	if pulled != digest {
		return nil, Prompt{}, fmt.Errorf("%q: pulled %s, expected %s: %w", ref, pulled, digest, ErrDigestMismatch)
	}
	bundle, err := oap.Unpack(raw)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("unpack %q: %w", ref, err)
	}

	if bundle.Manifest == nil {
		return nil, Prompt{}, fmt.Errorf("unpack %q: bundle has no manifest", ref)
	}
	// Validated here, before anything is looked up or worked out: among
	// other things it requires agent.version to be a semantic version, which
	// the downgrade check below depends on.
	if err := bundle.Validate(); err != nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: %w", ref, ErrUnreadableBundle, err)
	}
	agent := bundle.Manifest.Agent
	inst, err := d.Installed(ctx, bundle)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: %w", ref, ErrInstalledLookup, err)
	}
	var replaces *Replacement
	if inst.Found {
		replaces = replacementFor(ref, inst)
		if replaces.SameSource && replaces.Version != "" && isDowngrade(agent.Version, replaces.Version) {
			return nil, Prompt{}, fmt.Errorf("%q: %s %s is older than the installed %s: %w",
				ref, agent.Name, oap.DisplayVersion(agent.Version), oap.DisplayVersion(replaces.Version), ErrDowngrade)
		}
	}

	plan, err := d.Plan(ctx, bundle, digest)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: %w", ref, ErrPlan, err)
	}
	if plan.Lookup == nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: no way to read the cluster for the summary", ref, ErrPlan)
	}
	caps, err := oap.SummarizeCapabilities(plan.Nodes, plan.Lookup)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: %w", ref, ErrUnreadableBundle, err)
	}

	p := Prompt{Ref: ref, Digest: digest, Verified: pinned, Bundle: bundle, Capabilities: caps, Replaces: replaces, Plan: plan}
	approved, err := d.Confirm(p)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: %w", ref, ErrConfirmFailed, err)
	}
	if !approved {
		return nil, Prompt{}, fmt.Errorf("%q: %w", ref, ErrCancelled)
	}
	return raw, p, nil
}

// replacementFor describes the installed agent inst for the dialog. Its
// version counts only if it is a semantic version, and its source only if it
// parses as a reference; anything else is unknown, which skips the downgrade
// check and says so in the dialog rather than guessing.
func replacementFor(ref string, inst Installed) *Replacement {
	r := &Replacement{}
	if oap.ValidateAgentVersion(inst.Version) == nil {
		r.Version = inst.Version
	}
	if inst.Source == "" {
		return r
	}
	installed, err := oci.RepositoryOf(inst.Source)
	if err != nil {
		return r
	}
	r.Source = installed
	linked, err := oci.RepositoryOf(ref)
	r.SameSource = err == nil && linked == installed
	return r
}

// isDowngrade reports whether offered is an older version than installed.
// Both are semantic versions by the time it is called (Manifest.Validate and
// replacementFor see to it); a pair that still fails to parse is not ordered.
func isDowngrade(offered, installed string) bool {
	o, err := semver.NewVersion(offered)
	if err != nil {
		return false
	}
	i, err := semver.NewVersion(installed)
	if err != nil {
		return false
	}
	return o.LessThan(i)
}

// namedDigest returns the digest ref is addressed by, if it is addressed by
// one ("host/repo@sha256:…") rather than a tag.
func namedDigest(ref string) (string, bool) {
	parsed, err := registry.ParseReference(ref)
	if err != nil {
		return "", false
	}
	d, err := parsed.Digest()
	if err != nil {
		return "", false
	}
	return d.String(), true
}

// DialogText renders the confirmation dialog. Source, digest, signature
// status and any installed version come first, then what the agent would be
// granted, then the bundle's own name and description. Every bundle-supplied
// string is flattened by desktop.FlattenDialogText, so none can forge a line.
func DialogText(p Prompt) (title, message string) {
	sig := "not verified"
	if p.Verified {
		sig = "verified (OAP agents key)"
	}
	short := strings.TrimPrefix(p.Digest, "sha256:")
	if len(short) > 12 {
		short = short[:12]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Source: %s\nDigest: %s\nSignature: %s\n", p.Ref, short, sig)
	if p.Replaces != nil {
		fmt.Fprintf(&b, "Replaces installed: %s\n", replacementText(*p.Replaces))
	}
	if len(p.Plan.TakesOver) > 0 {
		fmt.Fprintf(&b, "Takes over, overwriting now and deleting on uninstall: %s\n", itemListAll(p.Plan.TakesOver, maxCapabilityRunes))
	}
	b.WriteString("\n")
	writeCapabilities(&b, p.Capabilities)
	b.WriteString("\n")
	if p.Bundle != nil && p.Bundle.Manifest != nil {
		a := p.Bundle.Manifest.Agent
		name := a.DisplayName
		if name == "" {
			name = a.Name
		}
		fmt.Fprintf(&b, "Agent: %s %s", desktop.FlattenDialogText(name, maxNameRunes), desktop.FlattenDialogText(oap.DisplayVersion(a.Version), maxNameRunes))
		if d := desktop.FlattenDialogText(a.Description, maxDescRunes); d != "" {
			fmt.Fprintf(&b, "\nDescription: %s", d)
		}
	}
	return "Install agent?", b.String()
}

const (
	maxNameRunes = 80
	maxDescRunes = 300
)

const (
	// maxCapabilityItems caps each capability line, so a bundle that bundles
	// fifty MCP servers cannot push the rest of the dialog off screen.
	maxCapabilityItems = 5
	maxCapabilityRunes = 120
)

// replacementText says which installed agent is replaced. Only one from the
// link's own repository is the same agent (and only then was a downgrade
// checked); any other is named by where it came from, or said to have no
// recorded source, so the person approving knows a different agent goes.
func replacementText(r Replacement) string {
	version := "unknown version"
	if r.Version != "" {
		version = desktop.FlattenDialogText(oap.DisplayVersion(r.Version), maxNameRunes)
	}
	switch {
	case r.SameSource && r.Version != "":
		return version
	case r.SameSource:
		return "this agent, at an " + version
	case r.Source != "":
		return fmt.Sprintf("an agent of the same name from %s, %s", desktop.FlattenDialogText(r.Source, maxCapabilityRunes), version)
	default:
		return "an agent of the same name with no recorded source, " + version
	}
}

// itemList renders items for one dialog line: each flattened and capped at
// maxRunes, at most maxCapabilityItems of them, then "; and N more". An item
// that itself contains the separator or a quote is quoted, with its own
// quotes and backslashes escaped, so no item can read as two items or as
// the count that ends the list.
func itemList(items []string, maxRunes int) string {
	return itemListUpTo(items, maxRunes, maxCapabilityItems)
}

// itemListAll is itemList without the item cap, for a list where every
// entry must be named: what the install takes over.
func itemListAll(items []string, maxRunes int) string {
	return itemListUpTo(items, maxRunes, len(items))
}

func itemListUpTo(items []string, maxRunes, maxItems int) string {
	shown := items
	if len(shown) > maxItems {
		shown = shown[:maxItems]
	}
	parts := make([]string, len(shown))
	for i, item := range shown {
		parts[i] = quoteItem(desktop.FlattenDialogText(item, maxRunes))
	}
	out := strings.Join(parts, "; ")
	if more := len(items) - len(shown); more > 0 {
		out += fmt.Sprintf("; and %d more", more)
	}
	return out
}

func quoteItem(s string) string {
	if !strings.ContainsAny(s, `;"`) {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// writeCapabilities renders c as one bullet line per kind of grant, in a
// fixed order. A graph that grants nothing says so, so the absence of the
// section is never ambiguous.
func writeCapabilities(b *strings.Builder, c oap.Capabilities) {
	if c.Empty() {
		b.WriteString("This agent bundles no tools, servers, credentials, network access or skills from git, uses nothing already on your cluster, and hands work to no other agent.\n")
		return
	}
	b.WriteString("This agent gets:\n")
	for _, line := range []struct {
		label string
		items []string
		// max overrides maxCapabilityRunes for this line's items.
		max int
	}{
		{label: "MCP servers", items: c.MCPServers},
		{label: "Sidecar toolboxes", items: c.SidecarToolboxes},
		{label: "Sandbox tools", items: c.Toolspecs},
		{label: "Network access", items: c.Network},
		{label: "Credentials", items: c.Credentials},
		{label: "Secrets you'll be asked for", items: c.Secrets},
		{label: "Shared cluster resources", items: c.ClusterDeps},
		{label: "Bundled agents", items: c.Agents},
		// What the agent uses without the bundle bringing it: invisible
		// otherwise, so it gets its own line.
		{label: "Uses these already on your cluster", items: c.Existing},
		{label: "Skills fetched from git", items: c.SkillSources},
		{label: "Channels set up for it", items: c.Channels},
		// Delegation reaches agents the bundle does not contain, which the
		// person approving has no other way to see, so both lines say where
		// those agents are.
		{label: "Can hand work to these agents already on your cluster", items: c.Subagents},
		// A label rule is longer than a name and subagentRuleText has
		// already bounded it clause by clause; cutting it again at the item
		// cap would hide the end of a rule without saying so.
		{label: "Can also hand work to any agent already on your cluster", items: subagentRuleTexts(c.SubagentRules), max: maxRuleRunes},
	} {
		if len(line.items) == 0 {
			continue
		}
		fmt.Fprintf(b, "\u2022 %s: %s\n", line.label, itemList(line.items, cmp.Or(line.max, maxCapabilityRunes)))
	}
}

const (
	// maxRuleRunes caps one label rule in the dialog.
	maxRuleRunes = 300
	// ruleContinues ends a rule some of whose clauses did not fit, so a rule
	// is never shown looking complete when it is not.
	ruleContinues = " (the rule continues with more conditions not shown here)"
	// ruleTooLong stands in for a rule whose first clause does not fit.
	ruleTooLong = "by a label rule too long to show here (see the bundle)"
)

func subagentRuleTexts(rules []oap.SubagentRule) []string {
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = subagentRuleText(r)
	}
	return out
}

// subagentRuleText renders r as the end of the sentence "can also hand work
// to any agent already on your cluster ...": the required clauses joined by
// "and", then "unless" and the exclusions joined by "or" (any one excludes).
// Clauses are added whole, in order, while the text stays within
// maxRuleRunes; when one does not fit, the rest are left out and the text
// ends with ruleContinues. Exclusions come last, so they are what a long
// rule loses first; a rule shown without one would read as reaching more
// agents than it does, and one shown without a requirement likewise, hence
// the marker. A clause is never cut part-way: a label name or value shown
// truncated would be a different label.
func subagentRuleText(r oap.SubagentRule) string {
	// The modes are what the rule's agents may be asked to do; they are
	// never cut, so their room is reserved first.
	modes := ""
	if len(r.Modes) > 0 {
		modes = " (each " + desktop.FlattenDialogText(strings.Join(r.Modes, ", "), maxCapabilityRunes) + ")"
	}
	budget := maxRuleRunes - len([]rune(ruleContinues)) - len([]rune(modes))
	var b strings.Builder
	used, shown := 0, 0
	add := func(sep, clause string) bool {
		clause = desktop.FlattenDialogText(clause, maxRuleRunes)
		n := len([]rune(sep)) + len([]rune(clause))
		if used+n > budget {
			return false
		}
		b.WriteString(sep)
		b.WriteString(clause)
		used += n
		shown++
		return true
	}
	total := len(r.Required) + len(r.Excluded)
	fits := true
	for i, clause := range r.Required {
		sep := ""
		if i > 0 {
			sep = ", and "
		}
		if fits = add(sep, clause); !fits {
			break
		}
	}
	for i, clause := range r.Excluded {
		if !fits {
			break
		}
		sep := ", unless "
		if i > 0 {
			sep = ", or "
		}
		fits = add(sep, clause)
	}
	switch {
	case shown == 0:
		return ruleTooLong + modes
	case shown < total:
		return b.String() + ruleContinues + modes
	}
	return b.String() + modes
}
