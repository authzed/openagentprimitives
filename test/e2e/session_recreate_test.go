//go:build e2e

// A session's name is derived from its channel and thread, and its memory scope
// is keyed by that name, so a session created after its predecessor was deleted
// opens onto a transcript that is not its own.
package e2e_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/test/e2e"
)

// requestUserText joins the text of every user message in req.
func requestUserText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		for _, c := range m.Content {
			b.WriteString(c.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// requestContaining returns the first request whose user messages contain text.
func requestContaining(t *testing.T, h *e2e.Harness, text string) llm.Request {
	t.Helper()
	for _, r := range h.LLM.Requests() {
		if strings.Contains(requestUserText(r), text) {
			return r
		}
	}
	require.Failf(t, "no model request", "no request carried the user message %q", text)
	return llm.Request{}
}

// TestSessionRecreatedUnderADeletedName_AnswersItsFirstMessage deletes an
// answered session and sends one more message in the same thread. The message
// creates a session under the same name; it must be answered, from a clean
// conversation, and a runner restarted under that new session must still resume
// rather than run its first message again.
func TestSessionRecreatedUnderADeletedName_AnswersItsFirstMessage(t *testing.T) {
	ctx := context.Background()
	h := e2e.Start(t, e2e.Options{AgentDir: "testdata/agent-centerdot-companies"})
	// Class admission validates the allowlist, so every declared tool needs a
	// handler even though this scenario calls none.
	for _, tool := range []string{"list_companies", "list_contacts_for_company"} {
		h.MCP.OnTool(tool, func(map[string]any) any { return map[string]any{"results": []any{}} })
	}
	h.WaitForAgentClassValid("centerdot-companies", 30*time.Second)
	h.LLM.OnUserMessage("hello").Reply(e2e.RespondToUser("hello yourself"))
	h.LLM.OnUserMessage("second request").Reply(e2e.RespondToUser("second answer"))
	h.LLM.OnUserMessage("third request").Reply(e2e.RespondToUser("third answer"))
	// Catch-all for the runner's probe after each reply.
	h.LLM.On(func(llm.Request) bool { return true }).Reply(e2e.EndTurn()).Repeating()

	h.SendUserMessage("hello")
	h.ExpectAgentReply(e2e.Contains("hello yourself"))
	ns, name := h.SessionRef()
	h.WaitForSessionPhase(ns, name, spiceboxv1alpha1.AgentSessionPhaseIdle, 30*time.Second)

	key := client.ObjectKey{Namespace: ns, Name: name}
	var first spiceboxv1alpha1.AgentSession
	require.NoError(t, h.K8s.Get(ctx, key, &first))
	require.NoError(t, h.K8s.Delete(ctx, &first))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(h.K8s.Get(ctx, key, &spiceboxv1alpha1.AgentSession{}))
	}, 30*time.Second, 50*time.Millisecond, "the finalizer must let the deleted session go")
	// envtest runs no garbage collector, so collect what the deleted session owned.
	require.NoError(t, client.IgnoreNotFound(h.K8s.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns, Name: agentsession.MemoryTokenSecretName(&first),
	}})))

	h.SendUserMessage("second request")
	h.ExpectAgentReply(e2e.Contains("second answer"))

	var second spiceboxv1alpha1.AgentSession
	require.NoError(t, h.K8s.Get(ctx, key, &second), "the new session must reuse the deleted one's name")
	require.NotEqual(t, first.UID, second.UID)
	opening := requestUserText(requestContaining(t, h, "second request"))
	assert.NotContains(t, opening, "hello", "the deleted session's conversation must not reach the new session's model")
	assert.Equal(t, 1, strings.Count(opening, "second request"), "the message must be placed exactly once")

	// Same session, new runner: it resumes its own conversation.
	h.WaitForSessionPhase(ns, name, spiceboxv1alpha1.AgentSessionPhaseIdle, 30*time.Second)
	require.NoError(t, h.RunnerFactory().Stop(ctx, &second))
	h.SendUserMessage("third request")
	h.ExpectAgentReply(e2e.Contains("third answer"))
	resumed := requestUserText(requestContaining(t, h, "third request"))
	assert.Equal(t, 1, strings.Count(resumed, "second request"), "a restart must resume without placing the first message again")
	assert.NotContains(t, resumed, "hello")
	h.AssertNoStrandedInbox()
}
