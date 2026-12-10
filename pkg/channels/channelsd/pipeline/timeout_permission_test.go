// pkg/channels/channelsd/pipeline/timeout_permission_test.go
//
// TimeoutPermissionRequest / publishPermissionTimeoutApplied must publish the
// generic interaction_applied kind (category permission_request,
// Outcome=Expired), never permission_decision_applied. The Slack kind has no
// consumer for the latter, so publishing it would strand a timed-out join
// prompt on the requester's surface forever; only the generic
// sendDecisionApplied path (pkg/channels/channelkinds/slack/interaction.go)
// resolves the card.
package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

// TestTimeoutPermissionRequestPublishesInteractionApplied verifies a lapsed
// join request publishes a generic interaction_applied envelope — not the
// legacy permission_decision_applied — on the session's OUT subject, and
// clears the matching PendingRequesters entry, flipping
// PermissionRequestPending False once none remain.
func TestTimeoutPermissionRequestPublishesInteractionApplied(t *testing.T) {
	sess := existingSession(t, "c1-perm-timeout", "U_OWNER", spiceboxv1alpha1.AgentSessionPhaseRunning)
	p, _, _, nats, cli := newPipeline(t, sess)

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), client.ObjectKeyFromObject(sess), &got), "get session before seeding pending requester")
	got.Status.PendingRequesters = []spiceboxv1alpha1.PendingRequester{{
		Kind:        "slack",
		ExternalID:  "UREQ",
		Email:       "requester@example.com",
		RequestRef:  "perm-timeout-1",
		RequestedAt: metav1.Now(),
	}}
	got.Status.Conditions = []metav1.Condition{{
		Type:               spiceboxv1alpha1.AgentSessionConditionPermissionRequestPending,
		Status:             metav1.ConditionTrue,
		Reason:             "RequesterPending",
		LastTransitionTime: metav1.Now(),
	}}
	seedApprovalStatus(t, cli, &got)

	require.NoError(t, p.TimeoutPermissionRequest(context.Background(), sess.Namespace, sess.Name, "perm-timeout-1"), "TimeoutPermissionRequest")

	// permission_decision_applied must NOT be published: no surface consumes it.
	legacySuffix := ".out." + string(channelevents.KindPermissionDecisionApplied)
	for _, s := range nats.subjects {
		assert.False(t, strings.HasSuffix(s, legacySuffix), "must not publish the legacy permission_decision_applied kind; subject=%s", s)
	}

	// The generic interaction_applied envelope must land on OUT (no .in — a
	// join is pre-runner, so there is no runner-side resume to unblock).
	appliedSuffix := ".out." + string(channelevents.KindInteractionApplied)
	found := false
	for i, s := range nats.subjects {
		if !strings.HasSuffix(s, appliedSuffix) {
			continue
		}
		var env channelevents.Envelope
		require.NoError(t, json.Unmarshal(nats.payloads[i], &env), "unmarshal envelope")
		var pl channelevents.InteractionAppliedPayload
		require.NoError(t, json.Unmarshal(env.Payload, &pl), "unmarshal applied payload")
		assert.Equal(t, categories.PermissionRequest, pl.Category, "Category")
		assert.Equal(t, "perm-timeout-1", pl.RequestRef, "RequestRef")
		assert.Equal(t, channelevents.OutcomeExpired, pl.Outcome, "Outcome")
		assert.Nil(t, pl.DecidedBy, "no one decided a timeout")
		assert.Empty(t, pl.ResponseRef, "no click means no response_url to round-trip")
		found = true
	}
	assert.True(t, found, "expected an OUT interaction_applied envelope; subjects=%v", nats.subjects)

	var after spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), client.ObjectKeyFromObject(sess), &after), "Get after TimeoutPermissionRequest")
	assert.Empty(t, after.Status.PendingRequesters, "pending entry cleared on timeout")
	cond := conditions.Find(after.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionPermissionRequestPending)
	if assert.NotNil(t, cond, "PermissionRequestPending condition") {
		assert.Equal(t, metav1.ConditionFalse, cond.Status, "condition flips False once no requesters remain")
	}
}

// TestTimeoutPermissionRequest_JoinRequestStampedDuringExpirySurvives: expiring
// one join request must not drop another stamped while the expiry was being
// written. The expiry removes its entry from the queue it read; put back over
// a queue that has since gained a requester, that entry would vanish and the
// condition would say nothing is outstanding while an owner is being asked.
func TestTimeoutPermissionRequest_JoinRequestStampedDuringExpirySurvives(t *testing.T) {
	const cond = spiceboxv1alpha1.AgentSessionConditionPermissionRequestPending
	sess := existingSession(t, "c1-perm-timeout-race", "U_OWNER", spiceboxv1alpha1.AgentSessionPhaseRunning)
	_, _, _, _, inner := newPipeline(t, sess)
	key := client.ObjectKeyFromObject(sess)

	// stamp adds a join request the way handlePermissionDeny records one: the
	// entry and a True condition counting the queue, in one locked write.
	stamp := func(c client.Client, externalID, requestRef string) {
		var cur spiceboxv1alpha1.AgentSession
		require.NoError(t, c.Get(context.Background(), key, &cur), "get session before stamping %s", requestRef)
		cp := cur.DeepCopy()
		cp.Status.PendingRequesters = append(cp.Status.PendingRequesters, spiceboxv1alpha1.PendingRequester{
			Kind: "slack", ExternalID: externalID, Email: externalID + "@example.com",
			RequestRef: requestRef, RequestedAt: metav1.Now(),
		})
		conditions.Set(cp, &cp.Status.Conditions, metav1.Condition{
			Type: cond, Status: metav1.ConditionTrue, Reason: "RequesterPending",
		})
		require.NoError(t, applyApprovalStatus(context.Background(), c, cp, &cur), "stamp %s", requestRef)
	}
	stamp(inner, "UREQ1", "perm-1")

	cli := collideOnFirstStatusPatch(t, inner, func(c client.Client) { stamp(c, "UREQ2", "perm-2") })
	p, _, _, nats := newPipelineOn(t, cli)
	require.NoError(t, p.TimeoutPermissionRequest(context.Background(), sess.Namespace, sess.Name, "perm-1"), "TimeoutPermissionRequest")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, inner.Get(context.Background(), key, &got))
	require.Len(t, got.Status.PendingRequesters, 1, "the expired request is removed and the one stamped meanwhile is kept")
	assert.Equal(t, "perm-2", got.Status.PendingRequesters[0].RequestRef)
	assert.True(t, conditions.IsTrue(got.Status.Conditions, cond), "the condition must stay True while a join request is outstanding")
	assert.Len(t, nats.subjects, 1, "the lapse is announced once, however many times the write was redone")
}
