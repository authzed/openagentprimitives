//go:build e2e

package stop_phrase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	pkgmemory "github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
	"github.com/authzed/openagentprimitives/test/e2e"
)

// TestStopPhrase_StopsALiveRoundWithoutAnotherModelCall sends the default stop
// phrase into a session whose runner is live: the agent asked a question and
// is parked in-process on await_user_message (AwaitIdleTTL). The stop travels
// the real inbound path — channelsd matches the phrase, records it, asks the
// runner to stop and wakes it — and must:
//
//  1. end the round without calling the model again (any further call hits
//     the catch-all rule below and is counted);
//  2. post the session_stopped notice to the channel, once;
//  3. leave the session Idle, its transcript ending with the agent's stopped
//     turn after the recorded stop phrase, so a stray resume parks;
//  4. leave the conversation usable: the next message is answered.
func TestStopPhrase_StopsALiveRoundWithoutAnotherModelCall(t *testing.T) {
	h := e2e.Start(t, e2e.Options{
		AgentDir:     e2e.TestdataDir("agent-centerdot-companies"),
		AwaitIdleTTL: 30 * time.Second,
	})
	h.MCP.OnTool("list_companies", func(_ map[string]any) any { return map[string]any{"results": []any{}} })
	h.MCP.OnTool("list_contacts_for_company", func(_ map[string]any) any { return map[string]any{"results": []any{}} })
	h.WaitForAgentClassValid("centerdot-companies", 30*time.Second)

	const question = "Which region should I look at first?"
	h.LLM.OnUserMessage("checkout is slow").Reply(
		e2e.RespondToUser(question),
		e2e.ToolUse("await_user_message", map[string]any{}),
	).Repeating()
	h.LLM.OnUserMessage("hello again").Reply(e2e.RespondToUser("Back again."))
	calledAfterStop := 0
	h.LLM.On(func(llm.Request) bool { calledAfterStop++; return true }).
		Reply(e2e.ToolUse("agent_work_complete", map[string]any{"summary": "kept going"})).Repeating()

	h.SendUserMessage("look into why checkout is slow")
	h.ExpectAgentReply(e2e.Contains(question))

	ns := h.Namespace()
	sess := e2e.FindOnlyAgentSession(t, h, ns)
	h.WaitForSessionPhase(ns, sess.Name, spiceboxv1alpha1.AgentSessionPhaseRunning, 30*time.Second)

	h.SendUserMessage("stop")

	e2e.Eventually(t, 30*time.Second, func() bool {
		return countCategory(h, categories.SessionStopped) >= 1
	}, "the session_stopped notice reaches the channel")
	h.WaitForSessionPhase(ns, sess.Name, spiceboxv1alpha1.AgentSessionPhaseIdle, 30*time.Second)

	assert.Equal(t, 1, countCategory(h, categories.SessionStopped), "the channel is told once")
	assert.Zero(t, calledAfterStop, "the model is not called after the stop")

	readCtx := pkgmemory.WithSystemApproval(context.Background(), "e2e-test")
	turns, err := turn.NewAppender(h.MemStore(), pkgmemory.Scope{Kind: "session", ID: ns + "/" + sess.Name}).ReadAll(readCtx)
	require.NoError(t, err)
	var last pkgmemory.Turn
	sawStopPhrase := false
	for _, tn := range turns {
		if tn.Role == "user" && e2e.FirstText(tn.Content) == "stop" {
			sawStopPhrase = true
		}
		if (tn.Role == "user" || tn.Role == "assistant") && tn.Index >= last.Index {
			last = tn
		}
	}
	assert.True(t, sawStopPhrase, "the stop phrase is recorded for the next turn to read:%s", e2e.DumpTurns(turns))
	assert.Equal(t, "assistant", last.Role, "the transcript ends with the agent's stopped turn:%s", e2e.DumpTurns(turns))
	assert.Contains(t, e2e.FirstText(last.Content), "asked me to")

	// The stop ended a round, not the conversation: the next message is
	// answered as usual.
	h.SendUserMessage("hello again")
	h.ExpectAgentReply(e2e.Contains("Back again."))
}

func countCategory(h *e2e.Harness, category string) int {
	n := 0
	for _, p := range h.PublishedApprovalPrompts() {
		if p.Payload.Category == category {
			n++
		}
	}
	return n
}
