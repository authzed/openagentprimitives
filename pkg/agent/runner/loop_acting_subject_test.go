package runner_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmfake "github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// actingSubjectProbe records the loop's ActingSubject each time the model
// calls it, the moment write_document reads it for a revision's author.
type actingSubjectProbe struct {
	loop *runner.Loop
	seen []string
}

func (p *actingSubjectProbe) Name() string                 { return "probe_actor" }
func (p *actingSubjectProbe) Kind() tool.Kind              { return tool.KindMeta }
func (p *actingSubjectProbe) Description() string          { return "test-only: records the acting subject" }
func (p *actingSubjectProbe) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (p *actingSubjectProbe) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}
func (p *actingSubjectProbe) PermissionVariants() []authz.PermissionVariant { return nil }
func (p *actingSubjectProbe) Execute(context.Context, json.RawMessage, *tool.SessionContext) (tool.Result, error) {
	p.seen = append(p.seen, p.loop.ActingSubject())
	return tool.Result{Content: "ok", Trusted: true}, nil
}

// inboxInjector appends one inbox item while the agent works: a person's
// message (author set) or a schedule tick / operator notice (author empty).
type inboxInjector struct {
	name   string
	store  *turn.Appender
	author identity.Subject
	idx    int
}

func (w *inboxInjector) Name() string                 { return w.name }
func (w *inboxInjector) Kind() tool.Kind              { return tool.KindMeta }
func (w *inboxInjector) Description() string          { return "test-only: writes an inbox turn" }
func (w *inboxInjector) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (w *inboxInjector) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}
func (w *inboxInjector) PermissionVariants() []authz.PermissionVariant { return nil }
func (w *inboxInjector) Execute(ctx context.Context, _ json.RawMessage, _ *tool.SessionContext) (tool.Result, error) {
	err := w.store.Append(ctx, memory.Turn{
		Index: w.idx, Role: "inbox", Author: w.author,
		Content: []memory.ContentBlock{{Type: "text", Text: "more"}},
	})
	return tool.Result{Content: "queued", Trusted: true}, err
}

const actingService = "service:nightly-report"

// scheduledSession makes the fixture's session a scheduler-spawned one: no
// starter, a userless input, and a declared service subject.
func scheduledSession(l *runner.Loop, sess *spiceboxv1alpha1.AgentSession) {
	sess.Annotations = map[string]string{spiceboxv1alpha1.AnnotationAuthzServiceSubject: actingService}
	l.ResolveAuthSubjects(sess, &spiceboxv1alpha1.AgentClass{
		Status: spiceboxv1alpha1.AgentClassStatus{UserlessInput: true},
	})
}

// A scheduled session's own turn is the service's; a person's turn is that
// person's; the next authorless turn (another tick) is the service's again,
// not the person who spoke last.
func TestLoopActingSubject_ScheduledSessionAcrossTurns(t *testing.T) {
	l, _, sess, store := newLoopFixture(t, []llmfake.Step{
		callStep("tu_1", "probe_actor", `{}`),
		callStep("tu_2", "inject_bob", `{}`),
		awc("tu_3"),
		callStep("tu_4", "probe_actor", `{}`),
		callStep("tu_5", "inject_tick", `{}`),
		awc("tu_6"),
		callStep("tu_7", "probe_actor", `{}`),
		awc("tu_8"),
	})
	l.ChannelAttached = true
	scheduledSession(l, sess)
	probe := &actingSubjectProbe{loop: l}
	l.Tools = append(meta.Load(), probe,
		&inboxInjector{name: "inject_bob", store: store, author: turnBob, idx: 99},
		&inboxInjector{name: "inject_tick", store: store, idx: 100})

	ctx := memory.WithSystemApproval(context.Background(), "test")
	require.NoError(t, l.Run(ctx))
	assert.Equal(t, []string{actingService, turnBob.String(), actingService}, probe.seen)
}

// A session a person started: their turn is theirs, a second person's turn is
// the second person's, and an authorless turn after both is the session's
// run-as subject (its starter), not the second person who spoke last.
func TestLoopActingSubject_PersonStartedSessionAcrossTurns(t *testing.T) {
	l, _, sess, store := newLoopFixture(t, []llmfake.Step{
		callStep("tu_1", "probe_actor", `{}`),
		callStep("tu_2", "inject_bob", `{}`),
		awc("tu_3"),
		callStep("tu_4", "probe_actor", `{}`),
		callStep("tu_5", "inject_notice", `{}`),
		awc("tu_6"),
		callStep("tu_7", "probe_actor", `{}`),
		awc("tu_8"),
	})
	l.ChannelAttached = true
	sess.Annotations = map[string]string{spiceboxv1alpha1.AnnotationStartedByCanonicalID: turnAlice.String()}
	l.ResolveAuthSubjects(sess, &spiceboxv1alpha1.AgentClass{})
	l.StartedByCanonical = spiceboxv1alpha1.ResolveStartedByCanonical(sess)
	probe := &actingSubjectProbe{loop: l}
	l.Tools = append(meta.Load(), probe,
		&inboxInjector{name: "inject_bob", store: store, author: turnBob, idx: 99},
		&inboxInjector{name: "inject_notice", store: store, idx: 100})

	ctx := memory.WithSystemApproval(context.Background(), "test")
	require.NoError(t, l.Run(ctx))
	assert.Equal(t, []string{turnAlice.String(), turnBob.String(), turnAlice.String()}, probe.seen)
}

// A person's request stays theirs while the turn goes on: across a tool
// result, and across an authorless inbound that lands mid-turn (here a runner
// restarted inside an await, the shape a resume takes after a restart).
func TestLoopActingSubject_ResumesKeepTheTurnsRequester(t *testing.T) {
	t.Run("tool results within the turn", func(t *testing.T) {
		l, _, sess, store := newLoopFixture(t, []llmfake.Step{
			callStep("tu_1", "probe_actor", `{}`),
			callStep("tu_2", "probe_actor", `{}`),
			awc("tu_3"),
		})
		l.ChannelAttached = true
		scheduledSession(l, sess)
		probe := &actingSubjectProbe{loop: l}
		l.Tools = append(meta.Load(), probe)
		seedTranscript(t, store, "", "agent_work_complete")
		ctx := memory.WithSystemApproval(context.Background(), "test")
		require.NoError(t, store.Append(ctx, memory.Turn{Index: 3, Role: "inbox", Author: turnAlice, Content: []memory.ContentBlock{{Type: "text", Text: "please"}}}))

		require.NoError(t, l.Run(ctx))
		assert.Equal(t, []string{turnAlice.String(), turnAlice.String()}, probe.seen)
	})
	t.Run("an authorless inbound mid-turn", func(t *testing.T) {
		l, _, sess, store := newLoopFixture(t, []llmfake.Step{
			callStep("tu_1", "probe_actor", `{}`),
			awc("tu_2"),
		})
		l.ChannelAttached = true
		scheduledSession(l, sess)
		probe := &actingSubjectProbe{loop: l}
		l.Tools = append(meta.Load(), probe)
		seedTranscript(t, store, turnAlice, "await_user_message")
		ctx := memory.WithSystemApproval(context.Background(), "test")
		require.NoError(t, store.Append(ctx, memory.Turn{Index: 3, Role: "inbox", Content: []memory.ContentBlock{{Type: "text", Text: "The test finished."}}}))

		require.NoError(t, l.Run(ctx))
		assert.Equal(t, []string{turnAlice.String()}, probe.seen)
	})
	t.Run("the same authorless inbound at rest opens a turn of its own", func(t *testing.T) {
		l, _, sess, store := newLoopFixture(t, []llmfake.Step{
			callStep("tu_1", "probe_actor", `{}`),
			awc("tu_2"),
		})
		l.ChannelAttached = true
		scheduledSession(l, sess)
		probe := &actingSubjectProbe{loop: l}
		l.Tools = append(meta.Load(), probe)
		seedTranscript(t, store, turnAlice, "agent_work_complete")
		ctx := memory.WithSystemApproval(context.Background(), "test")
		require.NoError(t, store.Append(ctx, memory.Turn{Index: 3, Role: "inbox", Content: []memory.ContentBlock{{Type: "text", Text: "The test finished."}}}))

		require.NoError(t, l.Run(ctx))
		assert.Equal(t, []string{actingService}, probe.seen)
	})
}
