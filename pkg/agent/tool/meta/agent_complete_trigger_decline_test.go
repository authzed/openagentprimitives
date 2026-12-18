package meta_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/completion"
	"github.com/authzed/openagentprimitives/pkg/agent/completion/kinds/plansteps"
	"github.com/authzed/openagentprimitives/pkg/agent/completion/kinds/triggerconcluded"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/plans"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/triggerstatus"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// triggeredSession is a session whose input binding is a trigger-status
// reporting kind, so trigger-status-concluded applies to it.
func triggeredSession(t *testing.T, kindName string) *tool.SessionContext {
	t.Helper()
	c := fakeclient.NewClientBuilder().WithScheme(tsScheme(t)).WithObjects(&spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-1", Namespace: tsNamespace},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			InputChannel: &spiceboxv1alpha1.ChannelBinding{Name: tsChannel, Kind: kindName, Key: tsKey},
		},
	}).Build()
	return &tool.SessionContext{
		Namespace: tsNamespace, Name: "sess-1", K8sClient: c,
		State:        state.NewRegistry(state.Deps{}),
		SubmitResult: func(tool.AgentResult) {},
	}
}

// TestAgentWorkComplete_BypassingTheTriggerRequirementRecordsTheDecline: an
// agent that finishes without answering its trigger, and says why, has made
// that reason the round's outcome. The session's trigger-status record keeps
// it so the pinned opening message can say so instead of "in progress".
func TestAgentWorkComplete_BypassingTheTriggerRequirementRecordsTheDecline(t *testing.T) {
	k := registerTriggerFake(t, "faketrigger-decline")
	sess := triggeredSession(t, k.name)

	tl := meta.NewAgentWorkComplete(meta.CompletionConfig{
		Requirements: []string{triggerconcluded.Key},
		RecordBypass: func(context.Context, completion.Bypass) error { return nil },
	})
	res, err := tl.Execute(context.Background(),
		json.RawMessage(`{"summary":"skipped","bypass_reason":"Skipped: opened by an automation account"}`), sess)
	require.NoError(t, err)
	require.False(t, res.IsError, "content: %s", res.Content)
	require.True(t, res.Terminal)

	ts, ok := triggerstatus.TryFrom(sess)
	require.True(t, ok)
	reason, declined := ts.Declined()
	assert.True(t, declined)
	assert.Equal(t, "Skipped: opened by an automation account", reason)
}

// A bypass of some OTHER requirement says nothing about the trigger: the agent
// may yet have answered it, or the class may not ask for an answer at all.
func TestAgentWorkComplete_BypassOfAnotherRequirementDeclinesNothing(t *testing.T) {
	k := registerTriggerFake(t, "faketrigger-decline-other")
	sess := triggeredSession(t, k.name)
	store, ok := plans.TryFrom(sess)
	require.True(t, ok)
	_, err := store.Update(context.Background(), "main", plans.ParentRef{}, plans.Content{
		Items: []plans.Item{{ID: "s1", Label: "write the summary", Status: plans.StatusPending}},
	})
	require.NoError(t, err)

	tl := meta.NewAgentWorkComplete(meta.CompletionConfig{
		Requirements: []string{plansteps.Key},
		RecordBypass: func(context.Context, completion.Bypass) error { return nil },
	})
	res, err := tl.Execute(context.Background(),
		json.RawMessage(`{"summary":"partial","bypass_reason":"ran out of time"}`), sess)
	require.NoError(t, err)
	require.False(t, res.IsError, "content: %s", res.Content)

	ts, _ := triggerstatus.TryFrom(sess)
	_, declined := ts.Declined()
	assert.False(t, declined)
}

// A bypass that could not be recorded did not happen, so it declines nothing.
func TestAgentWorkComplete_UnrecordedBypassDeclinesNothing(t *testing.T) {
	k := registerTriggerFake(t, "faketrigger-decline-unrecorded")
	sess := triggeredSession(t, k.name)

	tl := meta.NewAgentWorkComplete(meta.CompletionConfig{
		Requirements: []string{triggerconcluded.Key},
		RecordBypass: func(context.Context, completion.Bypass) error { return assert.AnError },
	})
	res, err := tl.Execute(context.Background(),
		json.RawMessage(`{"summary":"skipped","bypass_reason":"automation PR"}`), sess)
	require.NoError(t, err)
	require.True(t, res.IsError)

	ts, _ := triggerstatus.TryFrom(sess)
	_, declined := ts.Declined()
	assert.False(t, declined)
}
