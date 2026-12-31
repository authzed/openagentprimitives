package capability

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
)

func init() { Register(&subagentsCapability{}) }

var _ SectionOfferer = subagentsCapability{}

// subagentsCapability contributes the delegating side of a delegation:
// delegate, which opens one, and reply_to_subagent, which answers a child
// that came back with a question. The child's own side (ask_parent) is a
// different capability, because a delegated child is not required to hold
// this grant — nothing about being delegated TO implies being allowed to
// delegate.
//
// Opt-in (DefaultOn == false) on purpose, the same posture as
// credential_update: delegation creates platform objects (a SubagentRequest,
// and if approved a whole child AgentSession) and spends the session tree's
// own budget, so an AgentClass has to ask for it rather than inherit it. The
// determination that actually guards a delegation -- roster membership,
// graph validity, identity monotonicity, budget -- lives operator-side in
// pkg/controllers/subagentrequest; this gate is the coarser "should this
// agent be able to ask at all".
type subagentsCapability struct{}

func (subagentsCapability) Name() string          { return "subagents" }
func (subagentsCapability) DefaultOn() bool       { return false }
func (subagentsCapability) Infrastructural() bool { return false }

// ParseConfig has no capability-specific sub-config, only the common
// {enabled} flag the caller (Assemble, via agentcaps.GrantOf) already parses
// out of the same raw blob before this ever runs -- see knowledge.go /
// planning.go for the identical no-op shape.
func (subagentsCapability) ParseConfig(json.RawMessage) (Config, error) { return nil, nil }

// Offer is the plain-Capability view of OfferWithSections: the same tools,
// the same skip, the section dropped.
func (c subagentsCapability) Offer(o OfferContext) ([]tool.Tool, *SkipReason) {
	tools, _, skip := c.OfferWithSections(o)
	return tools, skip
}

// OfferWithSections offers the delegating tools and, beside them, the list of
// agents this one may delegate to — without it the model has to guess class
// names, which a front door reaching specialists through a selector cannot
// do at all.
func (subagentsCapability) OfferWithSections(o OfferContext) ([]tool.Tool, []PromptSection, *SkipReason) {
	if o.Env.SubagentCreate == nil || o.Env.SubagentPoll == nil {
		return nil, nil, &SkipReason{Capability: "subagents", Reason: "no subagent request client wired into the runner"}
	}
	// A class that declares no roster and no selector was never given anyone
	// to delegate to -- offering delegate here would be a tool that can only
	// ever be denied. Refusing it up front matches
	// request_credential_update's own "would have nothing to do" skip
	// reasoning. A selector that matches nothing YET still offers the tools:
	// specialists can be labelled in while this session runs, and the
	// operator decides membership at delegation time.
	if !o.Class.Spec.DelegatesAtAll() {
		return nil, nil, &SkipReason{Capability: "subagents", Reason: "spec.subagents and spec.subagentSelector declare no agents to delegate to"}
	}
	cfg := meta.DelegateConfig{
		Namespace:      o.Session.Namespace,
		SessionName:    o.Session.Name,
		Create:         o.Env.SubagentCreate,
		Poll:           o.Env.SubagentPoll,
		Send:           o.Env.SubagentSend,
		ResolveDataTag: o.Env.SubagentResolveDataTag,
		PollInterval:   2 * time.Second,
		Timeout:        o.Env.SubagentTimeout,
	}
	// Both tools, from the one config. reply_to_subagent additionally needs
	// Env.SubagentSend, which is absent on a session with no bus (a
	// kubectl-driven parent); it is offered anyway and refuses that call
	// explicitly, the same posture delegate itself takes toward a nil Create.
	//
	// Offered rather than withheld-with-a-SkipReason on purpose. Assemble does
	// append the tools that come back alongside a skip, so withholding one of
	// several IS expressible now (channel_interaction does exactly that with
	// respond_to_user) — but a SkipReason only reaches the runner's log, while
	// a refusal at call time reaches the MODEL, in the turn it asked, with the
	// reason attached. For a parent that will never have a bus that is the
	// better of the two.
	tools := []tool.Tool{
		meta.NewDelegateTool(cfg),
		meta.NewSubagentReplyTool(cfg),
		// send_input is delegate's mid-flight counterpart: `inputs` hands data
		// over AT the handoff, this one answers a child that asked for more
		// afterwards. Offered on the same terms as reply_to_subagent — a
		// parent with no way to bind refuses the call by name rather than
		// leaving the model to infer a missing tool.
		meta.NewSendInputTool(meta.SendInputConfig{
			Bind:           o.Env.SubagentBindDataSlot,
			ResolveDataTag: o.Env.SubagentResolveDataTag,
		}),
	}
	return tools, subagentsSections(o.Class.Status.ResolvedSubagents), nil
}

// subagentsSectionTitle heads the roster section. A named constant so a bundle
// can assert on it verbatim.
const subagentsSectionTitle = "Agents you can delegate to"

// maxSubagentDescription caps each member's description in the roster section.
// The text is another class's spec.description, written by whoever may edit
// that class, so it is bounded: enough to choose between specialists, not
// room for a second set of instructions.
const maxSubagentDescription = 200

// maxSubagentDisplayName caps each member's display name in the roster section,
// for the same reason: it is another class's spec.displayName, and the CRD puts
// no length on it. A name is a label, so it gets far less room than a
// description.
const maxSubagentDisplayName = 60

// oneLine collapses s onto one line and truncates it to limit runes, marking a
// cut with an ellipsis.
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > limit {
		return strings.TrimSpace(string(r[:limit-1])) + "…"
	}
	return s
}

// subagentUnavailable is what the roster section says about a member the
// digest pin check refuses, keyed by the refusal the AgentClass controller
// published. Fixed text on purpose: the refusal is a controller-owned value,
// and nothing a member class wrote reaches the prompt through it. Phrased for
// the delegating agent, whose roster it is.
var subagentUnavailable = map[v1.SubagentPinRefusal]string{
	v1.SubagentPinRefusalRequired:     "your roster does not pin it to a digest, which settings require",
	v1.SubagentPinRefusalConflict:     "your roster pins it to conflicting digests",
	v1.SubagentPinRefusalClassMissing: "the agent your roster pins does not exist",
	v1.SubagentPinRefusalUnrecorded:   "it has no recorded install digest to check your roster's pin against",
	v1.SubagentPinRefusalMismatch:     "its installed version is not the digest your roster pins",
}

// subagentUnavailableFallback stands in for a refusal this build has no words
// for, so an unrecognized status value is never echoed into the prompt.
const subagentUnavailableFallback = "delegation to it is currently refused"

// subagentUnavailableNote is added to the section's instructions only when a
// member is marked, so a roster with nothing refused reads as it always did.
//
// Advisory, not a prohibition. The mark is the published roster as it stood
// when the session started, and the runner does not re-read it; delegation
// is checked against live state on every call. A member fixed mid-session (a
// pin added, the member installed) is callable at once, so the agent is told
// it may try one when asked rather than refusing on the snapshot's word.
const subagentUnavailableNote = "A member marked unavailable was refused when this session started, for the reason shown, " +
	"and may have been fixed since. Don't pick it on your own; if someone asks for it or says it has been fixed, " +
	"you may delegate to it, since every delegation is checked again, and if it is still refused, " +
	"tell them why so its owner can fix it.\n"

// subagentsSections renders the class's published roster. Nothing when the
// roster is empty: the delegate tool's own refusal explains a miss, and an
// empty list would only read as "you can delegate to nobody" while a selector
// is waiting for its first match.
func subagentsSections(members []v1.ResolvedSubagent) []PromptSection {
	if len(members) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("Pass one of these names as `agent` to the delegate tool. Pick the one whose description fits the task; " +
		"if none fits, do the work yourself or say so.\n")
	if slices.ContainsFunc(members, func(m v1.ResolvedSubagent) bool { return m.Refusal != "" }) {
		b.WriteString(subagentUnavailableNote)
	}
	for _, m := range members {
		fmt.Fprintf(&b, "- `%s`", m.Name)
		if dn := oneLine(m.DisplayName, maxSubagentDisplayName); dn != "" && dn != m.Name {
			fmt.Fprintf(&b, " (%s)", dn)
		}
		if d := oneLine(m.Description, maxSubagentDescription); d != "" {
			fmt.Fprintf(&b, ": %s", d)
		}
		fmt.Fprintf(&b, " — modes: %s", strings.Join(m.Modes, ", "))
		// A marked member keeps its modes: the note above lets the agent
		// delegate to it when asked, and without them it would have to guess
		// a mode and could be refused for one the class does not permit.
		if m.Refusal != "" {
			why, ok := subagentUnavailable[m.Refusal]
			if !ok {
				why = subagentUnavailableFallback
			}
			fmt.Fprintf(&b, "; unavailable when this session started: %s", why)
		}
		b.WriteString("\n")
	}
	return []PromptSection{{Title: subagentsSectionTitle, Body: strings.TrimRight(b.String(), "\n")}}
}
