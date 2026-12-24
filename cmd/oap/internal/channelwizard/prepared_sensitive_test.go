package channelwizard

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/platform/oap"
)

// Registering every answer with the install's redactor turned the agent's own
// name, a "false" and the channel name into redaction tags everywhere they
// appeared in the install's output, including the Slack app manifest and the
// finishing `oap channel create` command the operator has to copy. Only a
// value the kind declared as a non-secret question is left in the clear; a
// secret answer, and anything no question declares (what a handoff or Resolve
// minted), stays redacted.
func TestPreparedRun_SensitiveValuesSkipDeclaredNonSecretAnswers(t *testing.T) {
	run := &PreparedRun{
		inputs: []oap.Question{
			{Name: "agentclass", Type: oap.QEnum},
			{Name: "slackapp", Type: oap.QBool},
			{Name: "channel-name", Type: oap.QString},
			{Name: "bot-token", Type: oap.QSecret},
		},
		answers: map[string]string{
			"agentclass":        "demo-agent",
			"slackapp":          "false",
			"channel-name":      "demo-slack",
			"bot-token":         "xoxb-123",
			"minted-by-handoff": "xapp-456",
		},
	}
	assert.ElementsMatch(t, []string{"xoxb-123", "xapp-456"}, run.SensitiveValues())
}

// A name declared both non-secret and secret (inputs and handoff fallbacks are
// not deduplicated) stays redacted: one secret declaration is enough.
func TestPreparedRun_SensitiveValuesRedactAKeyAnyDeclarationMarksSecret(t *testing.T) {
	for _, order := range [][]oap.QuestionType{{oap.QString, oap.QSecret}, {oap.QSecret, oap.QString}} {
		run := &PreparedRun{
			inputs: []oap.Question{
				{Name: "app-token", Type: order[0]},
				{Name: "app-token", Type: order[1]},
			},
			answers: map[string]string{"app-token": "xapp-789"},
		}
		assert.Equal(t, []string{"xapp-789"}, run.SensitiveValues(), "declared %v then %v", order[0], order[1])
	}
}
