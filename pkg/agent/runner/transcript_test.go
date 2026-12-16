package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	llmfake "github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/engine"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
	"github.com/authzed/openagentprimitives/pkg/memory/provenance"
)

// sharedName is the namespace/name every session in this file is created under.
var sharedName = memory.NamespacedName{Namespace: "default", Name: "reused"}

// incarnation is one AgentSession object that held sharedName, with the audit
// signing key the operator minted for it.
type incarnation struct {
	sess   *spiceboxv1alpha1.AgentSession
	signed memory.Memory
	pub    ed25519.PublicKey
}

func newIncarnation(t *testing.T, mem memory.Memory, uid string, createdAt time.Time) incarnation {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return incarnation{
		sess: &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{
			Namespace: sharedName.Namespace, Name: sharedName.Name,
			UID: types.UID(uid), CreationTimestamp: metav1.NewTime(createdAt),
		}},
		signed: provenance.NewSigningMemory(mem, provenance.NewSigner(priv, provenance.SessionPublisher(sharedName.Namespace, sharedName.Name))),
		pub:    pub,
	}
}

// run starts a runner for the incarnation, as its pod would, and returns the
// requests its model received.
func (i incarnation) run(t *testing.T, prompt string, replies ...string) []llm.Request {
	t.Helper()
	script := make([]llmfake.Step, 0, len(replies))
	for _, r := range replies {
		script = append(script, llmfake.Step{Resp: llm.Response{
			StopReason: "end_turn", Content: []llm.ContentBlock{{Type: "text", Text: r}},
		}})
	}
	provider := llmfake.New(script)
	l := &Loop{
		Memory:       SessionTranscript(i.signed, i.sess),
		Mem:          i.signed,
		SessionKey:   sharedName,
		AgentSession: i.sess,
		UserPrompt:   prompt,
		Engine:       engine.New(engine.Deps{Memory: i.signed}),
		Provider:     provider,
		Status:       LocalStatusPatcher(),
		Budget:       NewBudget(spiceboxv1alpha1.BudgetConfig{}, nil, time.Now()),
		AgentClass:   &spiceboxv1alpha1.AgentClass{},
	}
	ctx, cancel := context.WithTimeout(memory.WithSystemApproval(context.Background(), "test"), 10*time.Second)
	defer cancel()
	require.NoError(t, l.Run(ctx), "Run")
	return provider.Requests()
}

func userTexts(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		if m.Role == "user" {
			for _, c := range m.Content {
				b.WriteString(c.Text + "\n")
			}
		}
	}
	return b.String()
}

// A session created under a deleted one's name finds that session's transcript
// in its memory scope. It must act on the message that created it, once,
// without reading the old conversation, however the old one ended.
func TestRecreatedSessionActsOnItsOwnFirstMessage(t *testing.T) {
	const oldText, newText = "the old request", "the new request"
	oldCreated := time.Now().Add(-time.Hour)
	cases := []struct {
		name string
		// left is what the predecessor left in the scope; stamp is the session
		// UID its writers recorded, "" for turns written before they did.
		left  []memory.Turn
		stamp string
	}{
		{
			name:  "predecessor finished its round: the new prompt is answered",
			left:  []memory.Turn{userText(0, oldText), {Index: 1, Role: "assistant", Content: []memory.ContentBlock{{Type: "text", Text: "done"}}}},
			stamp: "old-uid",
		},
		{
			name: "predecessor's turns predate the session stamp: told apart by age",
			left: []memory.Turn{userText(0, oldText), {Index: 1, Role: "assistant", Content: []memory.ContentBlock{{Type: "text", Text: "done"}}}},
		},
		{
			name:  "predecessor died before replying: its request is not run again",
			left:  []memory.Turn{userText(0, oldText)},
			stamp: "old-uid",
		},
		{
			name: "predecessor left an undrained message: it is not run by the new session",
			left: []memory.Turn{
				userText(0, oldText),
				{Index: 1, Role: "assistant", Content: []memory.ContentBlock{{Type: "text", Text: "done"}}},
				{Index: 2, Role: "inbox", Content: []memory.ContentBlock{{Type: "text", Text: oldText + " again"}}},
			},
			stamp: "old-uid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			mem := memory.NewLocal(inmem.NewBackend())
			first := newIncarnation(t, mem, "old-uid", oldCreated)
			second := newIncarnation(t, mem, "new-uid", time.Now().Add(-time.Second))
			scope := memory.Scope{Kind: "session", ID: sharedName.Namespace + "/" + sharedName.Name}
			for _, tn := range tc.left {
				tn.SessionUID, tn.CreatedAt = tc.stamp, oldCreated.Add(time.Minute)
				require.NoError(t, turn.NewAppender(first.signed, scope).Append(ctx, tn))
			}

			reqs := second.run(t, newText, "answered")
			require.NotEmpty(t, reqs, "the message that created the session must reach the model")
			assert.Equal(t, 1, strings.Count(userTexts(reqs[0]), newText))
			assert.NotContains(t, userTexts(reqs[0]), oldText, "the old conversation must not reach the new session")

			assert.Empty(t, second.run(t, newText), "a restart of the finished session has nothing to do")

			// Both sessions' records stay, and one publisher chain covers them.
			all, err := mem.Query(ctx, memory.Query{Scope: scope, Kinds: []string{turn.KindName}})
			require.NoError(t, err)
			require.Greater(t, len(all.Entries), len(tc.left), "the predecessor's turns are kept")
			publisher := provenance.SessionPublisher(sharedName.Namespace, sharedName.Name)
			report := provenance.NewVerifier(provenance.MapKeyLookup{
				{Publisher: publisher, KeyID: provenance.KeyID(first.pub)}:  first.pub,
				{Publisher: publisher, KeyID: provenance.KeyID(second.pub)}: second.pub,
			}).VerifyChain(publisher, all.Entries, nil)
			assert.Empty(t, report.Findings)
		})
	}
}

// A runner pod that dies after placing the opening prompt and before the model
// answers is replaced by one that resumes: the prompt is already recorded, and
// the replacement answers it without placing it a second time. The session's
// first index is not 0 here, which is what the resume test has to account for.
func TestRecreatedSessionRestartedMidTurnResumes(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	mem := memory.NewLocal(inmem.NewBackend())
	first := newIncarnation(t, mem, "old-uid", time.Now().Add(-time.Hour))
	require.NotEmpty(t, first.run(t, "the old request", "done"))
	second := newIncarnation(t, mem, "new-uid", time.Now())

	// The state the dead runner left: its prompt, and nothing after it.
	transcript := SessionTranscript(second.signed, second.sess)
	start, err := transcript.FirstIndex(ctx)
	require.NoError(t, err)
	require.Positive(t, start)
	require.NoError(t, transcript.Append(ctx, userText(start, "the new request")))
	// A message for the deleted session, written late by another component.
	require.NoError(t, turn.NewAppender(mem, memory.Scope{Kind: "session", ID: "default/reused"}).Append(ctx, memory.Turn{
		Index: start, Role: "inbox", SessionUID: "old-uid", Content: []memory.ContentBlock{{Type: "text", Text: "late old message"}},
	}))

	reqs := second.run(t, "the new request", "answered")
	require.Len(t, reqs, 1)
	assert.Equal(t, 1, strings.Count(userTexts(reqs[0]), "the new request"), "resumed, not placed again")
	assert.NotContains(t, userTexts(reqs[0]), "old")
}

// A message's files arrive as a separate turn, which channelsd can write before
// the runner has placed the prompt. It sits above the predecessor's turns and
// belongs to the new session.
func TestRecreatedSessionReadsItsOwnEarlyInboxTurn(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	mem := memory.NewLocal(inmem.NewBackend())
	first := newIncarnation(t, mem, "old-uid", time.Now().Add(-time.Hour))
	require.NotEmpty(t, first.run(t, "the old request", "done"))
	// channelsd's clock may run behind the API server's.
	second := newIncarnation(t, mem, "new-uid", time.Now().Add(time.Minute))
	require.NoError(t, turn.NewAppender(mem, memory.Scope{Kind: "session", ID: "default/reused"}).Append(ctx, memory.Turn{
		Index: 2, Role: "inbox", SessionUID: "new-uid", Content: []memory.ContentBlock{{Type: "text", Text: "the attached file"}},
	}))

	reqs := second.run(t, "the new request", "answered")
	require.NotEmpty(t, reqs)
	assert.Contains(t, userTexts(reqs[0]), "the new request")
	assert.Contains(t, userTexts(reqs[0]), "the attached file")
	assert.NotContains(t, userTexts(reqs[0]), "the old request")
}

// A fork child's opening turns are copied from its parent, parent's stamp and
// times included. It continues that conversation rather than starting clean.
func TestForkedSessionKeepsTheTurnsCopiedFromItsParent(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	mem := memory.NewLocal(inmem.NewBackend())
	child := newIncarnation(t, mem, "child-uid", time.Now())
	child.sess.Spec.ForkedFrom = "parent"
	scope := memory.Scope{Kind: "session", ID: "default/reused"}
	for _, tn := range []memory.Turn{
		userText(0, "the parent's request"),
		{Index: 1, Role: "assistant", Content: []memory.ContentBlock{{Type: "text", Text: "done"}}},
		{Index: 2, Role: "inbox", Content: []memory.ContentBlock{{Type: "text", Text: "the edited message"}}},
	} {
		tn.SessionUID, tn.CreatedAt = "parent-uid", time.Now().Add(-time.Hour)
		require.NoError(t, turn.NewAppender(mem, scope).Append(ctx, tn))
	}

	reqs := child.run(t, "the edited message", "answered")
	require.NotEmpty(t, reqs)
	assert.Contains(t, userTexts(reqs[0]), "the parent's request")
	assert.Equal(t, 1, strings.Count(userTexts(reqs[0]), "the edited message"))
}
