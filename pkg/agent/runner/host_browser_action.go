package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
	"github.com/authzed/openagentprimitives/pkg/x/stringsx"
)

// buildBrowserActionPending builds the browser_action card: one browser
// action the review put to a person, decided by the session approve-set like
// content_inspection and login_human_step, approve/deny, no grant.
//
// What is trusted and what is not. The lead names the action and the site in
// plain words from values this host controls: the operation (one of five),
// the target's kind (a closed set of roles, anything else "element") and the
// canonical host. Everything read from the page or written by the agent — the
// target's text, where a form sends, what will be typed, the page address, and
// the review's own reason — goes in the excerpt, which every surface renders
// inert. The page screenshot rides as a link (#27's private-detail placement).
func (h *runnerHost) buildBrowserActionPending(ctx context.Context, reqID string, ask pipeline.ApprovalAsk) (*pendingApproval, error) {
	if h.l.InteractionRequestPublish == nil {
		return nil, fmt.Errorf("browser_action approval unavailable (interaction publish hook not configured)")
	}
	facts, ok := ask.Payload["facts"].(browser.ActionFacts)
	if !ok {
		return nil, fmt.Errorf("browser_action approval: ask carries no action facts")
	}
	reason, _ := ask.Payload["reason"].(string)
	sessNS, sessName := h.sess.Namespace, h.sess.Name

	approveSet := "agentsession:" + sessNS + "/" + sessName + "#approve"
	approvers, err := h.resolveInteractionApprovers(ctx, approveSet, nil)
	if err != nil {
		return nil, fmt.Errorf("resolve browser_action approvers: %w", err)
	}
	if len(approvers) == 0 {
		return nil, fmt.Errorf("browser_action approval has no resolvable approvers for %s: %w", approveSet, pipeline.ErrNoApprovers)
	}

	// The card expires when the call stops waiting: the ask's own timeout,
	// which the runner sets to the class's approval timeout.
	ttl := ask.Timeout
	if ttl <= 0 {
		ttl = h.loginHumanStepTTL()
	}
	pl := channelevents.InteractionRequestPayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: sessNS, Name: sessName},
		Category:        categories.BrowserAction,
		RequestRef:      reqID,
		Lead:            browserActionLead(facts),
		Fields: []channelevents.InteractionField{
			{Label: "Action", Value: browserActionVerb(facts.Op)},
			{Label: "Site", Value: siteOrUnknown(facts.Host)},
		},
		Excerpt:       browserActionExcerpt(facts, reason),
		Actions:       approveDenyActions(),
		Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers, Approvers: approvers},
		ExpiresAt:     expiresAtPtr(hostNow().Add(ttl)),
		Interruptible: true,
	}
	if h.captureScreenshot != nil {
		pl.ScreenshotURL, pl.Fields = withScreenshot(ctx, h.captureScreenshot, reqID, pl.Fields, 0)
	}
	env, err := channelevents.BuildEnvelope(sessNS, sessName, channelevents.KindInteractionRequest, pl)
	if err != nil {
		return nil, fmt.Errorf("build browser_action interaction envelope: %w", err)
	}
	publish := h.l.InteractionRequestPublish
	return &pendingApproval{
		kind: categories.BrowserAction,
		onPublish: func(c context.Context) error {
			return publish(c, sessNS, sessName, env)
		},
	}, nil
}

// browserTargetKinds names the target roles a lead may mention; any other
// role is "element", so nothing the page chose reaches the trusted lead.
var browserTargetKinds = map[string]string{
	"button": "a button", "link": "a link", "textbox": "a text field", "searchbox": "a search field",
	"combobox": "a list", "checkbox": "a checkbox", "radio": "an option", "tab": "a tab",
	"menuitem": "a menu item", "option": "an option", "switch": "a switch",
}

func browserActionLead(f browser.ActionFacts) string {
	target := browserTargetKinds[f.Role]
	if target == "" {
		target = "an element"
	}
	site := siteOrUnknown(f.Host)
	switch f.Op {
	case "click":
		if f.Submits {
			return "Allow the agent to submit a form on " + site + "?"
		}
		return "Allow the agent to click " + target + " on " + site + "?"
	case "type":
		return "Allow the agent to type into " + target + " on " + site + "?"
	case "press":
		return "Allow the agent to press a key on " + site + "?"
	case "select":
		return "Allow the agent to choose from " + target + " on " + site + "?"
	case "submit":
		return "Allow the agent to submit a form on " + site + "?"
	default:
		return "Allow the agent to act on " + site + "?"
	}
}

func browserActionVerb(op string) string {
	switch op {
	case "click":
		return "Click"
	case "type":
		return "Type"
	case "press":
		return "Press a key"
	case "select":
		return "Choose an option"
	case "submit":
		return "Submit a form"
	default:
		return "Act"
	}
}

func siteOrUnknown(host string) string {
	if host == "" {
		return "an unknown site"
	}
	return host
}

// browserActionExcerpt carries what came from the page and the agent, as data.
func browserActionExcerpt(f browser.ActionFacts, reason string) *channelevents.InteractionExcerpt {
	var b strings.Builder
	line := func(label, v string) {
		if v = strings.TrimSpace(v); v != "" {
			fmt.Fprintf(&b, "%s: %s\n", label, v)
		}
	}
	line("Target", f.Text)
	line("Sends to", f.FormAction)
	line("Will type", f.Value)
	line("Key", f.Key)
	line("Page", f.PageURL)
	line("Why it was flagged", reason)
	if b.Len() == 0 {
		return nil
	}
	return &channelevents.InteractionExcerpt{
		Label:   "What the page and the agent say about this action",
		Content: stringsx.CapRunes(strings.TrimSpace(b.String()), maxExcerptRunes),
	}
}
