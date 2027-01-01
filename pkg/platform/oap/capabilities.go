package oap

import (
	"fmt"
	"slices"
	"strings"

	"github.com/dustin/go-humanize/english"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// Capabilities is what installing a bundle graph would hand its agents: the
// tools they can call, the network they can reach, the credentials they hold,
// what they use that is already on the cluster, and the other agents they can
// reach. It is derived from the CRs the install will apply (after every
// question answer), for a consent prompt to show before the install, so it
// names things rather than judging them. Every entry is bundle-supplied text:
// a renderer must sanitize it.
type Capabilities struct {
	// MCPServers are bundled MCP servers, as "name (url)".
	MCPServers []string
	// SidecarToolboxes are bundled sidecar MCP servers, as "name (image)".
	SidecarToolboxes []string
	// Toolspecs are bundled sandbox tool specs, by name.
	Toolspecs []string
	// Network is every bundled egress grant: sandbox classes that allow
	// egress, sidecar toolbox host allowlists, and credential host scopes.
	Network []string
	// Credentials are bundled AgentIdentity credentials, as "identity/name (type)".
	Credentials []string
	// Secrets are the Secrets the install will ask the user to provide.
	Secrets []string
	// ClusterDeps are shared cluster-scoped resources the agent uses, as "Kind/name".
	ClusterDeps []string
	// Agents are the bundled dependency agents, as "path vVersion", followed
	// by the delegation modes beyond single_turn their parent grants them
	// ("helper v1.0.0 (can run tasks)").
	Agents []string
	// Existing are resources an AgentClass uses that the install does not
	// bring: they are already on the cluster, so the agent holds them without
	// the bundle showing them. Each is "<kind> <name>", in the order the class
	// names them ("identity github-admin", "MCP server prod-db"). A shared
	// resource already listed in ClusterDeps is not repeated.
	Existing []string
	// SkillSources are bundled skills fetched from git at install time, as
	// "name (repo URL)": outside content that becomes part of the agent.
	SkillSources []string
	// Channels are the channels the install sets up for the agent, as
	// "name (kind, role)".
	Channels []string
	// Subagents are the agents a bundled AgentClass names in spec.subagents
	// that do NOT come with the bundle: agents already on the cluster that
	// this one can hand work to. Each is "name", or "name (pinned
	// sha256:<12 hex>)" when the roster entry pins a digest, followed by the
	// delegation modes beyond single_turn spec.subagentModes grants it
	// ("billing (can run tasks, can chat)"). Bundled roster members are in
	// Agents instead.
	Subagents []string
	// SubagentRules are the label rules (spec.subagentSelector) by which a
	// bundled AgentClass can also reach agents already on the cluster, one
	// per distinct rule.
	SubagentRules []SubagentRule
}

// SubagentRule is one subagentSelector in words. An agent is reachable when
// every Required clause holds for it and no Excluded clause does. Each clause
// is a complete phrase about one label ("whose label team is support", "it
// has the label restricted"), in label-key order. A renderer may leave
// trailing clauses out, but only whole ones and only if it says so: a rule
// shown with a clause silently missing describes a different rule.
type SubagentRule struct {
	Required []string
	Excluded []string
	// Modes are the delegation modes beyond single_turn the selector grants
	// the agents it reaches, in words ("can run tasks").
	Modes []string
}

func (r SubagentRule) equal(o SubagentRule) bool {
	return slices.Equal(r.Required, o.Required) && slices.Equal(r.Excluded, o.Excluded) && slices.Equal(r.Modes, o.Modes)
}

// DisplayVersion is v as shown to a person: with a leading "v", added only
// when v does not already have one, so "1.2.0" and "v1.2.0" both read
// "v1.2.0" and never "vv1.2.0". Empty stays empty.
func DisplayVersion(v string) string {
	if v == "" || strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}

// Empty reports whether the graph grants nothing worth listing.
func (c Capabilities) Empty() bool {
	return len(c.MCPServers)+len(c.SidecarToolboxes)+len(c.Toolspecs)+len(c.Network)+
		len(c.Credentials)+len(c.Secrets)+len(c.ClusterDeps)+len(c.Agents)+
		len(c.Existing)+len(c.SkillSources)+len(c.Channels)+
		len(c.Subagents)+len(c.SubagentRules) == 0
}

// SummaryNode is one agent of an install graph as the install will apply it.
type SummaryNode struct {
	// Path is the agent's logical place in the graph; empty for the root.
	Path DependencyPath
	// Bundle supplies the manifest: version, secrets, cluster deps, channels.
	Bundle *Bundle
	// CRs are exactly the objects the install applies for this agent, after
	// question answers, capacity suggestions and renames. A summary of the
	// bundle as shipped would not do: an answer can rewrite any field of any
	// bundled CR, so "no network" in the bundle can be egress once installed.
	CRs []*unstructured.Unstructured
	// Children maps each agent embedded under this one, by the name its CRs
	// call it (its installed AgentClass name), to its Path.
	Children map[string]DependencyPath
	// OnCluster are bundled CRs the install does NOT apply because a live
	// copy is kept instead: a declared shared cluster resource that already
	// exists. The agent gets the live one, so the summary reads that, through
	// the LiveLookup, and never these bundled specs.
	OnCluster []*unstructured.Unstructured
}

// LiveLookup reads a resource as it is now on the cluster, by Kind and name
// (the install's namespace for a namespaced kind). found is false when it
// does not exist; an error means it could not be read.
type LiveLookup func(kind, name string) (obj *unstructured.Unstructured, found bool, err error)

// SummarizeCapabilities collects what installing nodes would grant, in node
// order (parents first, so the root's own grants lead). It must be given the
// CRs the install will apply (install.GraphPlan.SummaryNodes), never the
// bundle as shipped. A CR that does not decode as its declared kind is an
// error: a prompt that silently skipped it would understate what the user is
// approving.
//
// live reads what the agent gets from the cluster rather than the bundle: a
// kept shared resource (SummaryNode.OnCluster) and a sandbox class a toolbox
// or tool bundle runs on. A kept resource that cannot be read, or has gone,
// is an error, never a guess from the bundle. With a nil live a kept
// resource is an error too, and a referenced class is listed by name only.
func SummarizeCapabilities(nodes []SummaryNode, live LiveLookup) (Capabilities, error) {
	var c Capabilities
	// Everything the install brings, so a reference to it is not reported as
	// something already on the cluster.
	brought := map[string]bool{}
	shared := map[string]bool{}
	for _, n := range nodes {
		for _, cr := range n.CRs {
			if cr.GroupVersionKind().Group == spiceboxv1alpha1.GroupName {
				brought[cr.GetKind()+"/"+cr.GetName()] = true
			}
		}
		if n.Bundle != nil && n.Bundle.Manifest != nil {
			for _, d := range n.Bundle.Manifest.Requires.ClusterDeps {
				shared[d.Kind+"/"+d.Name] = true
			}
		}
	}
	// childModes are the modes beyond single_turn each bundled agent's parent
	// grants it, by the agent's path.
	childModes := map[string][]string{}
	for _, n := range nodes {
		where := n.Path.String()
		if where == "" {
			where = "<root>"
		}
		if n.Bundle == nil || n.Bundle.Manifest == nil {
			return Capabilities{}, fmt.Errorf("summarize %s: bundle has no manifest", where)
		}
		m := n.Bundle.Manifest
		for _, s := range m.Requires.Secrets {
			c.Secrets = append(c.Secrets, s.Name)
		}
		for _, d := range m.Requires.ClusterDeps {
			c.ClusterDeps = append(c.ClusterDeps, d.Kind+"/"+d.Name)
		}
		for _, ch := range m.Requires.Channels {
			c.Channels = append(c.Channels, fmt.Sprintf("%s (%s, %s)", ch.Name, ch.Kind, ch.Role))
		}
		r := refs{brought: brought, shared: shared, children: n.Children, childModes: childModes, live: live}
		for _, cr := range n.CRs {
			if err := c.addCR(cr, r); err != nil {
				return Capabilities{}, fmt.Errorf("summarize %s: %s %q: %w", where, cr.GetKind(), cr.GetName(), err)
			}
		}
		for _, kept := range n.OnCluster {
			if err := c.addOnCluster(kept.GetKind(), kept.GetName(), r); err != nil {
				return Capabilities{}, fmt.Errorf("summarize %s: %s %q kept as it is on the cluster: %w", where, kept.GetKind(), kept.GetName(), err)
			}
		}
	}
	for _, n := range nodes {
		if len(n.Path) == 0 {
			continue
		}
		entry := fmt.Sprintf("%s %s", n.Path, DisplayVersion(n.Bundle.Manifest.Agent.Version))
		if modes := childModes[n.Path.String()]; len(modes) > 0 {
			entry += " (" + strings.Join(modes, ", ") + ")"
		}
		c.Agents = append(c.Agents, entry)
	}
	return c, nil
}

// refs is what addCR needs to know about the rest of the graph.
type refs struct {
	brought, shared map[string]bool
	children        map[string]DependencyPath
	childModes      map[string][]string
	live            LiveLookup
	// onCluster marks a CR read live from the cluster, not from the bundle.
	onCluster bool
}

// onClusterMark follows the name of anything summarized from the cluster.
const onClusterMark = " (already on your cluster)"

// notEnforcedPerHost follows every sandbox or toolbox host list. Egress is
// enforced at L3/L4 only (see the session NetworkPolicies): the hosts are
// recorded for a DNS-aware policy controller to use, so a list must not
// read as stricter than the egress actually allowed.
const notEnforcedPerHost = "recorded, not enforced per host"

// addOnCluster summarizes the live copy of a kept resource. It existed when
// the install was planned; one that cannot be read or has since gone is an
// error, because the bundle's spec is not what the agent would get.
func (c *Capabilities) addOnCluster(kind, name string, r refs) error {
	if r.live == nil {
		return fmt.Errorf("no way to read the live resource")
	}
	obj, found, err := r.live(kind, name)
	if err != nil {
		return fmt.Errorf("read the live resource: %w", err)
	}
	if !found {
		return fmt.Errorf("the live resource is gone")
	}
	r.onCluster = true
	return c.addCR(obj, r)
}

func (c *Capabilities) addNetwork(entry string) {
	if !slices.Contains(c.Network, entry) {
		c.Network = append(c.Network, entry)
	}
}

// addCR records cr's grants. Skill (inline instructions) and SpiceboxToolkit
// (a CLI's description, which only a SpiceboxToolspec turns into a tool the
// agent is handed, and that toolspec is listed) grant nothing on their own,
// and AgentUI and ConfigMaps are presentation and data. An AgentClass
// contributes its delegation and the resources it uses that the install does
// not bring.
func (c *Capabilities) addCR(cr *unstructured.Unstructured, r refs) error {
	if cr.GroupVersionKind().Group != spiceboxv1alpha1.GroupName {
		return nil
	}
	name := cr.GetName()
	if r.onCluster {
		name += onClusterMark
	}
	switch cr.GetKind() {
	case "AgentClass":
		var o spiceboxv1alpha1.AgentClass
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		if err := c.addExisting(&o.Spec, r); err != nil {
			return err
		}
		return c.addDelegation(&o.Spec, r)
	case "SkillSource":
		var o spiceboxv1alpha1.SkillSource
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		c.SkillSources = append(c.SkillSources, fmt.Sprintf("%s (%s)", name, o.Spec.RepoURL))
	case "MCPServer":
		var o spiceboxv1alpha1.MCPServer
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		c.MCPServers = append(c.MCPServers, fmt.Sprintf("%s (%s)", name, o.Spec.Server.URL))
	case "SidecarToolbox":
		var o spiceboxv1alpha1.SidecarToolbox
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		image := o.Spec.Source.Image
		if image == "" {
			image = "built from an inline script"
		}
		c.SidecarToolboxes = append(c.SidecarToolboxes, fmt.Sprintf("%s (%s)", name, image))
		if hosts := o.Spec.Sandbox.Network.AllowedHosts; len(hosts) > 0 {
			c.addNetwork(fmt.Sprintf("toolbox %s: %s (%s)", name, strings.Join(hosts, ", "), notEnforcedPerHost))
		}
		// The class sets the toolbox's network mode; one the bundle does not
		// bring is read live.
		if err := c.addSandboxClassRef(o.Spec.Sandbox.Class, r); err != nil {
			return err
		}
	case "SpiceboxToolspec":
		c.Toolspecs = append(c.Toolspecs, name)
	case "SpiceboxClass":
		var o spiceboxv1alpha1.SpiceboxClass
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		if mode := o.Spec.Network.Mode; mode != "" && mode != spiceboxv1alpha1.NetworkModeNone {
			grant := fmt.Sprintf("sandbox %s: %s", name, mode)
			if hosts := o.Spec.Network.AllowedHosts; len(hosts) > 0 {
				grant += " (" + strings.Join(hosts, ", ") + ", " + notEnforcedPerHost + ")"
			}
			c.addNetwork(grant)
		}
	case "AgentIdentity":
		var o spiceboxv1alpha1.AgentIdentity
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		for _, cred := range o.Spec.Credentials {
			c.Credentials = append(c.Credentials, fmt.Sprintf("%s/%s (%s)", name, cred.Name, cred.Type))
			if len(cred.AllowedHosts) > 0 {
				c.addNetwork(fmt.Sprintf("credential %s/%s: %s", name, cred.Name, strings.Join(cred.AllowedHosts, ", ")))
			}
		}
	}
	return nil
}

func fromUnstructured(cr *unstructured.Unstructured, into any) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(cr.Object, into)
}

// pinDisplayHex is how much of a roster pin's digest is shown: the same
// twelve hex characters the dialog shows of the bundle's own digest.
const pinDisplayHex = 12

// existingKinds names, for each kind an AgentClass can reference, how the
// summary words it and the Kind a bundled copy would have.
var existingKinds = map[string]string{
	"identity":         "AgentIdentity",
	"MCP server":       "MCPServer",
	"sidecar toolbox":  "SidecarToolbox",
	"sandbox class":    "SpiceboxClass",
	"sandbox tool":     "SpiceboxToolspec",
	"workspace source": "WorkspaceSource",
}

// addExisting records what spec uses that the install does not bring: an
// identity, MCP server, toolbox, sandbox class or tool, or workspace source
// already on the cluster. Without it, a bundle holding nothing but an
// AgentClass that names an admin identity would read as granting nothing.
func (c *Capabilities) addExisting(spec *spiceboxv1alpha1.AgentClassSpec, r refs) error {
	c.addExistingRef("identity", spec.AgentIdentity, r)
	for _, m := range spec.MCPServers {
		c.addExistingRef("MCP server", m.Ref, r)
	}
	for _, t := range spec.SidecarToolboxes {
		c.addExistingRef("sidecar toolbox", t.Ref, r)
	}
	for _, tb := range spec.ToolBundles {
		c.addExistingRef("identity", tb.AgentIdentity, r)
		if err := c.addSandboxClassRef(tb.Class, r); err != nil {
			return err
		}
		for _, ts := range tb.Toolspecs {
			c.addExistingRef("sandbox tool", ts, r)
		}
	}
	if spec.WorkspaceSource != nil {
		c.addExistingRef("workspace source", spec.WorkspaceSource.Ref, r)
	}
	return nil
}

// addExistingRef lists a reference to what the install does not bring,
// once, unless it is a shared resource already listed in ClusterDeps.
func (c *Capabilities) addExistingRef(what, name string, r refs) {
	c.addExistingEntry(what, name, "", r)
}

func (c *Capabilities) addExistingEntry(what, name, note string, r refs) {
	if name == "" {
		return
	}
	key := existingKinds[what] + "/" + name
	entry := what + " " + name + note
	if r.brought[key] || r.shared[key] || slices.Contains(c.Existing, entry) {
		return
	}
	c.Existing = append(c.Existing, entry)
}

// addSandboxClassRef records a sandbox class a toolbox or tool bundle runs
// on. One the install brings is covered by its own SpiceboxClass entry. Any
// other is the live class: listed as already on the cluster (unless it is a
// declared shared resource, already listed), with its live network mode,
// read through r.live. A class that is not there is said to be missing
// rather than given a network it may never have; one that cannot be read is
// an error.
func (c *Capabilities) addSandboxClassRef(name string, r refs) error {
	if name == "" || r.brought["SpiceboxClass/"+name] {
		return nil
	}
	if r.live == nil {
		c.addExistingRef("sandbox class", name, r)
		return nil
	}
	obj, found, err := r.live("SpiceboxClass", name)
	if err != nil {
		return fmt.Errorf("read sandbox class %q on the cluster: %w", name, err)
	}
	if !found {
		c.addExistingEntry("sandbox class", name, " (not on your cluster)", r)
		return nil
	}
	c.addExistingRef("sandbox class", name, r)
	live := r
	live.onCluster = true
	return c.addCR(obj, live)
}

// modeWords are the delegation modes beyond single_turn, in the order they
// are shown, as the dialog words them. single_turn (one request, one answer)
// is what every roster member gets and needs no mention.
var modeWords = []struct{ mode, words string }{
	{spiceboxv1alpha1.SubagentModeTask, "can run tasks"},
	{spiceboxv1alpha1.SubagentModeChat, "can chat"},
	{spiceboxv1alpha1.SubagentModeAttended, "can talk with a person directly"},
}

// describeModes words declared, refusing a mode it does not know: an
// unrecognized mode is refused at admission, and guessing what it grants
// would put words in the dialog that may not be true.
func describeModes(declared []string) ([]string, error) {
	for _, m := range declared {
		if m != spiceboxv1alpha1.SubagentModeSingleTurn && !slices.ContainsFunc(modeWords, func(w struct{ mode, words string }) bool { return w.mode == m }) {
			return nil, fmt.Errorf("unknown delegation mode %q", m)
		}
	}
	var out []string
	for _, w := range modeWords {
		if slices.Contains(declared, w.mode) {
			out = append(out, w.words)
		}
	}
	return out, nil
}

// addDelegation records who a class can hand work to beyond its own bundle,
// and how. A roster member embedded in the bundle is reported on its Agents
// entry (through r.childModes); every other member is an agent already on
// the cluster. A selector the cluster would refuse is an error, like any
// other CR the summary cannot read.
func (c *Capabilities) addDelegation(spec *spiceboxv1alpha1.AgentClassSpec, r refs) error {
	for _, entry := range spec.Subagents {
		name, digest, pinned := spiceboxv1alpha1.SplitRosterEntry(entry)
		modes, err := describeModes(spec.SubagentModes[name])
		if err != nil {
			return fmt.Errorf("spec.subagentModes[%s]: %w", name, err)
		}
		if path, ok := r.children[name]; ok {
			if len(modes) > 0 {
				r.childModes[path.String()] = modes
			}
			continue
		}
		shown := name
		if pinned {
			algo, hex, _ := strings.Cut(digest, ":")
			shown = fmt.Sprintf("%s (pinned %s:%s)", name, algo, hex[:min(len(hex), pinDisplayHex)])
		}
		if len(modes) > 0 {
			shown += " (" + strings.Join(modes, ", ") + ")"
		}
		if !slices.Contains(c.Subagents, shown) {
			c.Subagents = append(c.Subagents, shown)
		}
	}

	if spec.SubagentSelector == nil {
		return nil
	}
	rule, err := describeSubagentSelector(spec.SubagentSelector)
	if err != nil {
		return err
	}
	if rule.Modes, err = describeModes(spec.SubagentSelector.Modes); err != nil {
		return fmt.Errorf("spec.subagentSelector.modes: %w", err)
	}
	if !slices.ContainsFunc(c.SubagentRules, rule.equal) {
		c.SubagentRules = append(c.SubagentRules, rule)
	}
	return nil
}

// describeSubagentSelector puts sel into words, one clause per requirement of
// the COMPILED selector, so only what the cluster itself would accept and
// match on is described, in the library's own order (by label key). A
// selector the cluster would refuse (see SubagentSelector.Compile) is an
// error: nothing true can be said about what it reaches.
//
// NotIn and DoesNotExist become exclusions stated as the label that rules an
// agent out. That is exact, not a paraphrase: "env notin (prod)" matches an
// agent with no env label at all, which is precisely "unless its label env is
// prod".
func describeSubagentSelector(sel *spiceboxv1alpha1.SubagentSelector) (SubagentRule, error) {
	compiled, err := sel.Compile()
	if err != nil {
		return SubagentRule{}, err
	}
	reqs, _ := compiled.Requirements()
	var rule SubagentRule
	for _, req := range reqs {
		is := fmt.Sprintf("label %s is %s", req.Key(), labelValues(req.ValuesUnsorted()))
		has := "the label " + req.Key()
		switch req.Operator() {
		case selection.Equals, selection.DoubleEquals, selection.In:
			rule.Required = append(rule.Required, "whose "+is)
		case selection.Exists:
			rule.Required = append(rule.Required, "which has "+has)
		case selection.NotIn, selection.NotEquals:
			rule.Excluded = append(rule.Excluded, "its "+is)
		case selection.DoesNotExist:
			rule.Excluded = append(rule.Excluded, "it has "+has)
		default:
			// A LabelSelector cannot express any other operator today. One
			// that could not be worded must not be dropped from the rule.
			return SubagentRule{}, fmt.Errorf("spec.subagentSelector: no wording for operator %q on label %q", req.Operator(), req.Key())
		}
	}
	return rule, nil
}

// labelValues words a requirement's value set: "gold", "gold or silver",
// "bronze, gold or silver". An empty label value is a legal value and is
// named rather than shown as nothing.
func labelValues(values []string) string {
	words := slices.Sorted(slices.Values(values))
	for i, w := range words {
		if w == "" {
			words[i] = "empty"
		}
	}
	return english.WordSeries(words, "or")
}
