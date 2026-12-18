package slack

import (
	"strings"
	"testing"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

// Facts of the payroll-q3 approval, each distinctive enough to count.
const (
	layoutJustification = "CODEWORD-2"
	layoutToolText      = "(no intent declared) (toolspec=ts-vaultnote). Allowed subcommands: read. Argv-only; flags must be in the allowed set."
	layoutAsk           = "*Approval Lab* wants to Read the contents of vault note payroll-q3."
	layoutPermission    = "Read this vault note"
	layoutArgs          = `{"note":"payroll-q3"}`
	layoutSession       = "slack-approval-lab-7f2d6819"
)

// payrollApproval is a tool approval of a sandbox toolspec, shaped as the
// runner publishes one: the ask as the body; Why, Permission and Tool as
// fields; and Details repeating the justification and the tool's description
// for the Show Details view.
func payrollApproval(t *testing.T) channelevents.InteractionRequestPayload {
	t.Helper()
	return channelevents.InteractionRequestPayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: "default", Name: layoutSession},
		Category:        categories.ToolApproval,
		RequestRef:      "req-payroll",
		Lead:            "Approval needed",
		Body:            layoutAsk,
		Fields: []channelevents.InteractionField{
			{Label: "Why", Value: layoutJustification},
			{Label: "Permission", Value: layoutPermission},
			{Label: "Tool", Value: layoutToolText},
		},
		Actions: approvalRequestFor(categories.ToolApproval, "U_APPROVER").Actions,
		Details: toolApprovalDetailsJSON(t, channelevents.ToolApprovalDetails{
			ResourceType: "vault_note", ResourceID: "payroll-q3", Permission: "read",
			StateImpact: "readonly", ArgsHash: "sha256:abc123", ArgsJSON: layoutArgs,
			ToolName: "ts-vaultnote", ToolDescription: layoutToolText, Justification: layoutJustification,
		}),
	}
}

// reviewModalText is everything a reader of the modal sees, in block order.
func reviewModalText(t *testing.T, view slackapi.ModalViewRequest) string {
	t.Helper()
	var b strings.Builder
	for _, block := range view.Blocks.BlockSet {
		switch v := block.(type) {
		case *slackapi.SectionBlock:
			if v.Text != nil {
				b.WriteString(v.Text.Text + "\n")
			}
		case *slackapi.ContextBlock:
			for _, el := range v.ContextElements.Elements {
				if txt, ok := el.(*slackapi.TextBlockObject); ok {
					b.WriteString(txt.Text + "\n")
				}
			}
		case *slackapi.ActionBlock:
			for _, el := range v.Elements.ElementSet {
				if btn, ok := el.(*slackapi.ButtonBlockElement); ok {
					b.WriteString("[" + btn.Text.Text + "]\n")
				}
			}
		case *slackapi.DividerBlock:
			b.WriteString("---\n")
		}
	}
	return b.String()
}

// TestReviewModalStatesEachFactOnceInDecisionOrder verifies the review modal
// reads as an approver decides: who wants to do what, why, what it touches;
// then the arguments being approved; then the technical detail; then the
// buttons. Every fact appears exactly once, and a tool's description is not
// labelled as coming from MCP — it may be a sandbox toolspec, as here.
func TestReviewModalStatesEachFactOnceInDecisionOrder(t *testing.T) {
	withRealCategories(t)
	view, err := buildInteractionReviewModal(payrollApproval(t), "default/"+layoutSession, testResponseURL, clickTarget{})
	require.NoError(t, err)
	text := reviewModalText(t, view)
	t.Logf("modal:\n%s", text)

	for _, fact := range []string{layoutJustification, "toolspec=ts-vaultnote", layoutPermission, "payroll-q3\"", layoutSession, "sha256:abc123"} {
		assert.Equal(t, 1, strings.Count(text, fact), "%q appears exactly once", fact)
	}
	assert.NotContains(t, text, "MCP", "a tool's description is not assumed to come from MCP")

	order := []string{
		"wants to Read the contents of vault note payroll-q3", // what is being asked
		layoutJustification,     // why
		layoutPermission,        // what it touches
		"*Arguments*",           // what exactly is approved
		"*Technical details*",   // the rest, for anyone who wants it
		"toolspec=ts-vaultnote", // the tool's own description
		"vault_note:payroll-q3", // the wire resource
		layoutSession,           // where it came from
		"[Approve]",
	}
	last := -1
	for _, want := range order {
		at := strings.Index(text, want)
		require.GreaterOrEqual(t, at, 0, "%q is shown", want)
		assert.Greater(t, at, last, "%q comes after what precedes it in the decision order", want)
		last = at
	}
}

// TestShowDetailsDoesNotCallEveryToolMCP verifies the Show Details view a
// directly-messaged approver opens labels a tool's description neutrally.
func TestShowDetailsDoesNotCallEveryToolMCP(t *testing.T) {
	blocks, err := renderRawInteractionDetailsModal(payrollApproval(t).Details, "req-payroll", "default/"+layoutSession)
	require.NoError(t, err)
	rendered := blocksJSON(t, blocks)
	assert.NotContains(t, rendered, "MCP")
	assert.Contains(t, rendered, "Tool description")
	assert.Equal(t, 1, strings.Count(rendered, "toolspec=ts-vaultnote"), "the description is shown once")
}

// TestDirectMessageCardReadsInDecisionOrder verifies the card an approver
// outside the conversation is sent reads in the same order as the modal, and
// states each fact once — the detail stays behind Show Details.
func TestDirectMessageCardReadsInDecisionOrder(t *testing.T) {
	withRealCategories(t)
	// What a reader sees: the card's sections and context lines, not the
	// machine data encoded in its buttons.
	text := reviewModalText(t, slackapi.ModalViewRequest{Blocks: slackapi.Blocks{
		BlockSet: interactionChildren(t, buildInteractionRequestBlocks(payrollApproval(t), "default/"+layoutSession)),
	}})
	for _, fact := range []string{layoutJustification, "toolspec=ts-vaultnote", layoutPermission, layoutSession} {
		assert.Equal(t, 1, strings.Count(text, fact), "%q appears exactly once on the card", fact)
	}
	ask := strings.Index(text, "wants to Read")
	why := strings.Index(text, layoutJustification)
	perm := strings.Index(text, layoutPermission)
	tool := strings.Index(text, "toolspec=ts-vaultnote")
	require.True(t, ask >= 0 && why >= 0 && perm >= 0 && tool >= 0)
	assert.True(t, ask < why && why < perm && perm < tool, "ask, why, permission, then tool")
	assert.NotContains(t, text, layoutArgs, "the arguments stay behind Show Details on the card")
}
