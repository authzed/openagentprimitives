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
// and the other agents that come with them. It is derived from the bundled
// CRs and manifests of the root and every dependency, for a consent prompt to
// show before the install, so it names things rather than judging them.
// Every entry is bundle-supplied text: a renderer must sanitize it.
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
	// Agents are the bundled dependency agents, as "path vVersion".
	Agents []string
	// Subagents are the agents a bundled AgentClass names in spec.subagents
	// that do NOT come with the bundle: agents already on the cluster that
	// this one can hand work to. Each is "name", or "name (pinned
	// sha256:<12 hex>)" when the roster entry pins a digest. Bundled roster
	// members are in Agents instead.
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
}

func (r SubagentRule) equal(o SubagentRule) bool {
	return slices.Equal(r.Required, o.Required) && slices.Equal(r.Excluded, o.Excluded)
}

// Empty reports whether the graph grants nothing worth listing.
func (c Capabilities) Empty() bool {
	return len(c.MCPServers)+len(c.SidecarToolboxes)+len(c.Toolspecs)+len(c.Network)+
		len(c.Credentials)+len(c.Secrets)+len(c.ClusterDeps)+len(c.Agents)+
		len(c.Subagents)+len(c.SubagentRules) == 0
}

// SummarizeCapabilities walks root and its dependencies (parents first, so the
// root's own grants lead) and collects what each would install. A CR that
// does not decode as its declared kind is an error: a prompt that silently
// skipped it would understate what the user is approving.
func SummarizeCapabilities(root *Bundle) (Capabilities, error) {
	var c Capabilities
	err := WalkDependencies(root, ParentsFirst, func(path DependencyPath, b *Bundle) error {
		where := graphDisplayPath(root, path)
		if b.Manifest == nil {
			return fmt.Errorf("summarize %s: bundle has no manifest", where)
		}
		if len(path) > 0 {
			c.Agents = append(c.Agents, fmt.Sprintf("%s v%s", path, b.Manifest.Agent.Version))
		}
		for _, s := range b.Manifest.Requires.Secrets {
			c.Secrets = append(c.Secrets, s.Name)
		}
		for _, d := range b.Manifest.Requires.ClusterDeps {
			c.ClusterDeps = append(c.ClusterDeps, d.Kind+"/"+d.Name)
		}
		crs, err := b.CRs()
		if err != nil {
			return fmt.Errorf("summarize %s: %w", where, err)
		}
		bundled := map[string]bool{}
		for _, dep := range b.Dependencies {
			if dep != nil && dep.Bundle != nil && dep.Bundle.Manifest != nil {
				bundled[dep.Bundle.Manifest.Agent.Name] = true
			}
		}
		for _, cr := range crs {
			if err := c.addCR(cr, bundled); err != nil {
				return fmt.Errorf("summarize %s: %s %q: %w", where, cr.GetKind(), cr.GetName(), err)
			}
		}
		return nil
	})
	return c, err
}

// addCR records cr's grants. Kinds that grant nothing on their own (skills,
// UI, ConfigMaps) are skipped. An AgentClass contributes only its delegation:
// everything else it can use is the bundled kinds below plus the cluster deps
// already listed. bundled is the set of agent names embedded in cr's own
// bundle.
func (c *Capabilities) addCR(cr *unstructured.Unstructured, bundled map[string]bool) error {
	if cr.GroupVersionKind().Group != spiceboxv1alpha1.GroupName {
		return nil
	}
	name := cr.GetName()
	switch cr.GetKind() {
	case "AgentClass":
		return c.addDelegation(cr, bundled)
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
			c.Network = append(c.Network, fmt.Sprintf("toolbox %s: %s", name, strings.Join(hosts, ", ")))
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
				grant += " (" + strings.Join(hosts, ", ") + ")"
			}
			c.Network = append(c.Network, grant)
		}
	case "AgentIdentity":
		var o spiceboxv1alpha1.AgentIdentity
		if err := fromUnstructured(cr, &o); err != nil {
			return err
		}
		for _, cred := range o.Spec.Credentials {
			c.Credentials = append(c.Credentials, fmt.Sprintf("%s/%s (%s)", name, cred.Name, cred.Type))
			if len(cred.AllowedHosts) > 0 {
				c.Network = append(c.Network, fmt.Sprintf("credential %s/%s: %s", name, cred.Name, strings.Join(cred.AllowedHosts, ", ")))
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

// addDelegation records who class can hand work to beyond its own bundle. It
// reads only the two delegation fields rather than decoding the whole
// AgentClass, so an unrelated field this build does not know cannot make the
// summary fail. A roster or selector it cannot read is an error, like any
// other CR the summary cannot read.
func (c *Capabilities) addDelegation(class *unstructured.Unstructured, bundled map[string]bool) error {
	roster, _, err := unstructured.NestedStringSlice(class.Object, "spec", "subagents")
	if err != nil {
		return fmt.Errorf("spec.subagents: %w", err)
	}
	for _, entry := range roster {
		name, digest, pinned := spiceboxv1alpha1.SplitRosterEntry(entry)
		if bundled[name] {
			continue
		}
		if pinned {
			algo, hex, _ := strings.Cut(digest, ":")
			name = fmt.Sprintf("%s (pinned %s:%s)", name, algo, hex[:min(len(hex), pinDisplayHex)])
		}
		if !slices.Contains(c.Subagents, name) {
			c.Subagents = append(c.Subagents, name)
		}
	}

	raw, found, err := unstructured.NestedMap(class.Object, "spec", "subagentSelector")
	if err != nil {
		return fmt.Errorf("spec.subagentSelector: %w", err)
	}
	if !found {
		return nil
	}
	var sel spiceboxv1alpha1.SubagentSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &sel); err != nil {
		return fmt.Errorf("spec.subagentSelector: %w", err)
	}
	rule, err := describeSubagentSelector(&sel)
	if err != nil {
		return err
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
