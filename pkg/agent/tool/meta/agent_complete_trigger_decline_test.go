package meta_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/pkg/agent/completion"
	"github.com/authzed/openagentprimitives/pkg/agent/completion/kinds/plansteps"
	"github.com/authzed/openagentprimitives/pkg/agent/completion/kinds/triggerconcluded"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/plans"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/triggerstatus"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
)

// triggeredSession is a session whose input binding is a trigger-status
// reporting kind, so trigger-status-concluded applies to it. funcs, when set,
// intercept the session's client — how a test makes the requirement's Check
// fail.
func triggeredSession(t *testing.T, kindName string, funcs ...interceptor.Funcs) *tool.SessionContext {
	t.Helper()
	b := fakeclient.NewClientBuilder().WithScheme(tsScheme(t)).WithObjects(&spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-1", Namespace: tsNamespace},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			InputChannel: &spiceboxv1alpha1.ChannelBinding{Name: tsChannel, Kind: kindName, Key: tsKey},
		},
	})
	for _, f := range funcs {
		b = b.WithInterceptorFuncs(f)
	}
	c := b.Build()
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

// The reason can echo untrusted trigger content onto a channel-visible pinned
// message, so it passes the same leakage gate update_opening_summary's body
// does. A refused reason is withheld from display — but the round still could
// not finish, so the decline stands, without the why.
func TestAgentWorkComplete_GatedReasonDeclinesWithoutShowingIt(t *testing.T) {
	cases := []struct {
		name       string
		gate       func(context.Context, *tool.SessionContext, string, []channelevents.AttachmentRef) error
		wantReason string
	}{
		{
			name:       "gate allows: the reason is shown",
			gate:       func(context.Context, *tool.SessionContext, string, []channelevents.AttachmentRef) error { return nil },
			wantReason: "Skipped: opened by an automation account",
		},
		{
			name: "gate refuses: declined, with no reason shown",
			gate: func(context.Context, *tool.SessionContext, string, []channelevents.AttachmentRef) error {
				return assert.AnError
			},
			wantReason: "",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k := registerTriggerFake(t, "faketrigger-decline-gate-"+string(rune('a'+i)))
			sess := triggeredSession(t, k.name)
			var bypasses []completion.Bypass
			var gated []string
			tl := meta.NewAgentWorkComplete(meta.CompletionConfig{
				Requirements: []string{triggerconcluded.Key},
				RecordBypass: func(_ context.Context, b completion.Bypass) error { bypasses = append(bypasses, b); return nil },
				LeakageGate: func(ctx context.Context, s *tool.SessionContext, text string, a []channelevents.AttachmentRef) error {
					gated = append(gated, text)
					return tc.gate(ctx, s, text, a)
				},
			})
			res, err := tl.Execute(context.Background(),
				json.RawMessage(`{"summary":"skipped","bypass_reason":"Skipped: opened by an automation account"}`), sess)
			require.NoError(t, err)
			require.False(t, res.IsError, "a refused display reason must not refuse the bypass; content: %s", res.Content)
			assert.Equal(t, []string{"Skipped: opened by an automation account"}, gated, "the reason is screened once")
			require.Len(t, bypasses, 1)
			assert.Equal(t, "Skipped: opened by an automation account", bypasses[0].Reason,
				"the bypass record keeps the agent's words either way")

			ts, _ := triggerstatus.TryFrom(sess)
			reason, declined := ts.Declined()
			assert.True(t, declined)
			assert.Equal(t, tc.wantReason, reason)
		})
	}
}

// A bypass over a trigger-status Check that ERRORED bypassed that requirement
// just the same. Without recording the decline, a triggered humanless session
// parks Idle at in_progress and channelsd renders "done" with the trigger
// unanswered.
func TestAgentWorkComplete_BypassOverAFailedTriggerCheckRecordsTheDecline(t *testing.T) {
	k := registerTriggerFake(t, "faketrigger-decline-checkerr")
	sess := triggeredSession(t, k.name, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return assert.AnError
		},
	})
	var bypasses []completion.Bypass
	tl := meta.NewAgentWorkComplete(meta.CompletionConfig{
		Requirements: []string{triggerconcluded.Key},
		RecordBypass: func(_ context.Context, b completion.Bypass) error { bypasses = append(bypasses, b); return nil },
	})
	res, err := tl.Execute(context.Background(),
		json.RawMessage(`{"summary":"skipped","bypass_reason":"could not read the pull request"}`), sess)
	require.NoError(t, err)
	require.False(t, res.IsError, "content: %s", res.Content)
	require.Len(t, bypasses, 1)
	require.Len(t, bypasses[0].Unmet, 1)
	assert.Equal(t, completion.KeyCheckFailed, bypasses[0].Unmet[0].Key, "the fixture must reach the check-failed path")

	ts, _ := triggerstatus.TryFrom(sess)
	reason, declined := ts.Declined()
	assert.True(t, declined, "the bypass covered the trigger requirement whose check failed")
	assert.Equal(t, "could not read the pull request", reason)
}
