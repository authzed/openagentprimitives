package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/openingsummary"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/triggerstatus"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	v1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

func TestRecomputePinnedMessage_OnlyWritesOnChange(t *testing.T) {
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	os, _ := openingsummary.TryFrom(sess)

	var writes []*v1alpha1.PinnedMessageStatus
	patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error { writes = append(writes, p); return nil }

	// hasOpening = true; not concluded; empty body -> in_progress, written once.
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 1, "identical state writes once")
	assert.Equal(t, v1alpha1.OpeningBadgeInProgress, writes[0].Badge)

	// Body change -> a second write.
	require.NoError(t, os.SetBody(context.Background(), "1 finding"))
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 2)
	assert.Equal(t, "1 finding", writes[1].Body)
}

// A triggered session whose agent finished without answering its trigger —
// bypassing trigger-status-concluded with a reason — must not leave its opening
// message reading "in progress". It reads "couldn't finish", and says why.
func TestRecomputePinnedMessage_DeclinedTriggerShowsCouldNotFinishWithReason(t *testing.T) {
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	os, _ := openingsummary.TryFrom(sess)
	require.NoError(t, os.SetBody(context.Background(), "Reviewing 1 file"))

	var writes []*v1alpha1.PinnedMessageStatus
	patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error { writes = append(writes, p); return nil }
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 1)
	assert.Equal(t, v1alpha1.OpeningBadgeInProgress, writes[0].Badge)

	ts, _ := triggerstatus.TryFrom(sess)
	ts.RecordDeclined("Skipped: opened by an automation account")
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.Len(t, writes, 2)
	assert.Equal(t, v1alpha1.OpeningBadgeCouldNotFinish, writes[1].Badge)
	assert.Equal(t, "Skipped: opened by an automation account", writes[1].Body,
		"the agent's reason replaces the progress body: it is the last word on this round")
}

// A real answer on the trigger outranks a decline: what the surface carries is
// what the opening message reports.
func TestRecomputePinnedMessage_ConcludedOutranksDeclined(t *testing.T) {
	sess := &tool.SessionContext{Namespace: "default", Name: "gh-sess", State: state.NewRegistry(state.Deps{})}
	ts, _ := triggerstatus.TryFrom(sess)
	ts.RecordDeclined("could not reach the repository")
	require.NoError(t, ts.RecordConcluded(context.Background(), channelkinds.TriggerOutcomeClean))

	var got *v1alpha1.PinnedMessageStatus
	patch := func(_ context.Context, p *v1alpha1.PinnedMessageStatus) error { got = p; return nil }
	require.NoError(t, recomputePinnedMessage(context.Background(), sess, true, patch))
	require.NotNil(t, got)
	assert.Equal(t, v1alpha1.OpeningBadgeClean, got.Badge)
}
