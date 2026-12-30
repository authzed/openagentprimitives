package runner

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The JIT tool-approval card must not print wire identifiers.
//
// It rendered "Tool: `gitlike_git`" and "Permission: `push`" — the internal
// tool id and the SpiceDB permission name — on a card a person decides from.
// The plan-gate card beside it resolves the same permission to its declared
// title ("Push commits to the remote repository") and the same resource to its
// display name, so one approval surface spoke English and the other spoke
// schema, for the same underlying call.
func TestToolApprovalFields_UseHumanCopyNotWireNames(t *testing.T) {
	fields := toolApprovalFields(toolApprovalCopy{
		ToolName:        "gitlike_git",
		ToolDescription: "Run git against the session's checkout.",
		Permission:      "push",
		ResourceType:    "git_repo",
		PermissionTitle: "Push commits to the remote repository",
		Justification:   "the user asked me to push",
		What:            "Push the fix branch.",
	})

	by := map[string]string{}
	for _, f := range fields {
		by[f.Label] = f.Value
	}

	assert.Equal(t, "Push commits to the remote repository", by["Permission"],
		"the declared title is what a human reads, exactly as the plan-gate card shows it")
	assert.NotContains(t, by["Tool"], "gitlike_git",
		"the internal tool id has no business on an approval surface")
	assert.Contains(t, by["Tool"], "Run git against",
		"the tool's own description is the human-readable stand-in")
	for label, v := range by {
		assert.NotContains(t, v, "`", "no backtick-wrapped wire values remain (%s)", label)
	}
}

// With no declared title, the permission still must not appear raw — it is
// detokenized against the resource type the way the plan-gate card's fallback
// does, so an undeclared title degrades to plain English rather than schema.
func TestToolApprovalFields_UndeclaredTitleDegradesToEnglish(t *testing.T) {
	fields := toolApprovalFields(toolApprovalCopy{
		ToolName:     "centerdot_update",
		Permission:   "update",
		ResourceType: "crm_company",
		What:         "Update the record.",
	})

	by := map[string]string{}
	for _, f := range fields {
		by[f.Label] = f.Value
	}
	assert.NotEqual(t, "update", by["Permission"], "the bare permission name is a wire value")
	assert.Contains(t, by["Permission"], "update")
	assert.Contains(t, by["Permission"], "crm company",
		"detokenized: the type reads as words, not as an identifier")
}

// A tool with no description falls back to a humanized form of its name rather
// than the raw id — an underscored identifier is still an identifier.
func TestToolApprovalFields_NoDescriptionHumanizesTheName(t *testing.T) {
	fields := toolApprovalFields(toolApprovalCopy{
		ToolName: "gitlike_git", Permission: "push", ResourceType: "git_repo", What: "x",
	})
	by := map[string]string{}
	for _, f := range fields {
		by[f.Label] = f.Value
	}
	require.NotEmpty(t, by["Tool"])
	assert.NotContains(t, by["Tool"], "_", "underscores are wire spelling")
	assert.NotContains(t, by["Tool"], "`")
}

// The deterministic What fallback (no summarizer) must not print the escaped
// object id either — that is the form SpiceDB stores, not one anybody reads.
func TestWhatLine_FallbackAvoidsWireIdentifiers(t *testing.T) {
	got := whatLine("", toolApprovalCopy{
		Permission:      "push",
		ResourceType:    "git_repo",
		ResourceID:      "https=3A//github=2Ecom/demo-org/demo-repo",
		PermissionTitle: "Push commits to the remote repository",
		ResourceLabel:   "demo-org/demo-repo",
	})

	assert.Contains(t, got, "Push commits to the remote repository")
	assert.Contains(t, got, "demo-org/demo-repo")
	assert.NotContains(t, got, "=3A", "the escaped id is storage spelling")
	assert.NotContains(t, got, "git_repo", "and the wire type name is an identifier")
}

// The card reads top to bottom as an approver decides: what is being asked,
// in one sentence; why; what it touches; and only then the tool itself, whose
// description is often machine-oriented (a toolspec's argv rules). The
// "what" sentence is the card's body, so it is not repeated as a field.
func TestToolApprovalCard_ReadsWhatWhyPermissionThenTool(t *testing.T) {
	c := toolApprovalCopy{
		ToolName:        "vaultnote",
		ToolDescription: "Allowed subcommands: read. Argv-only.",
		Permission:      "read",
		ResourceType:    "vault_note",
		PermissionTitle: "Read this vault note",
		Justification:   "the user asked for the quarter's figures",
		What:            "Read the contents of vault note payroll-q3.",
	}

	var labels []string
	for _, f := range toolApprovalFields(c) {
		labels = append(labels, f.Label)
	}
	assert.Equal(t, []string{"Why", "Permission", "Tool"}, labels,
		"reason, then what it touches, then the tool; the request itself is the body")
	assert.Equal(t, "*Approval Lab* wants to Read the contents of vault note payroll-q3.",
		toolApprovalBody("Approval Lab", c.What),
		"the body is the same sentence the conversation's public note shows")
}
