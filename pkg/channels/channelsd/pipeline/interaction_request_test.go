package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	citest "github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/testsupport"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

// registerContentInspectionCategory installs a snapshot guard and asserts the
// production content_inspection category (Park=AwaitingDecision, DecideApprovers,
// ResurfaceCached — the shape these park tests exercise) is registered.
// content_inspection is a real production row (categories.init()), so this must
// NOT register its own copy: that would panic on a duplicate. The snapshot is
// still needed — tests that Bind content_inspection rely on its cleanup (Reset
// + ResetBindings + re-register saved) to avoid a cross-test double-bind. Never
// a bare Reset.
func registerContentInspectionCategory(t *testing.T) {
	t.Helper()
	citest.WithRegistrySnapshot(t)
	c, ok := channelinteractions.Get("content_inspection")
	require.True(t, ok, "content_inspection must be a registered production category (blank-import categories)")
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingDecision, c.Park, "content_inspection parks at AwaitingDecision")
	require.Equal(t, channelinteractions.DecideApprovers, c.Deciders, "content_inspection decides via approvers")
	require.Equal(t, channelinteractions.ResurfaceCached, c.Resurface, "content_inspection resurfaces cached")
}

// ciInteractionRequest builds a minimal, valid content_inspection
// interaction_request payload keyed on reqID (approvers audience).
func ciInteractionRequest(reqID string) channelevents.InteractionRequestPayload {
	return channelevents.InteractionRequestPayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: "default", Name: "c1-abc"},
		Category:        "content_inspection",
		RequestRef:      reqID,
		Lead:            "Possible prompt injection — web_fetch output",
		Audience: channelevents.InteractionAudience{
			Scope:     channelevents.AudienceApprovers,
			Approvers: []channelevents.ExternalIdentity{{Kind: "slack", Subject: "user:owner@example.com"}},
		},
	}
}

// seedPendingInteraction installs a PendingInteraction on the fixture
// AgentSession through the same WriteOwned path production uses.
func seedPendingInteraction(t *testing.T, cli client.Client, key client.ObjectKey, pi spiceboxv1alpha1.PendingInteraction) {
	t.Helper()
	var sess spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), key, &sess), "Get before seed")
	cp := sess.DeepCopy()
	cp.Status.PendingInteractions = append(cp.Status.PendingInteractions, pi)
	seedApprovalStatus(t, cli, cp)
}

// TestHandleInteractionRequest_WritesEntryAndReEmits: a first
// interaction_request parks a self-contained PendingInteraction entry, derives
// the approver subject from the category's DeciderPolicy, copies the Lead into
// Summary, re-emits the request on OUT for the generic renderer — and writes NO
// phase-deriving status condition (addendum C-1).
func TestHandleInteractionRequest_WritesEntryAndReEmits(t *testing.T) {
	registerContentInspectionCategory(t)
	cli := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	sessKey := sessKeyForFixture()
	natsRec := &fakeNATS{}
	p := newTestPipeline(t, cli, &fakeAuthz{}, natsRec)

	env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name,
		channelevents.KindInteractionRequest, ciInteractionRequest("req-1"))
	require.NoError(t, err, "build envelope")

	require.NoError(t, p.HandleInteractionRequest(context.Background(), env),
		"HandleInteractionRequest")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), sessKey, &got), "Get session")
	require.Len(t, got.Status.PendingInteractions, 1,
		"one PendingInteraction parked: %+v", got.Status.PendingInteractions)
	pi := got.Status.PendingInteractions[0]
	assert.Equal(t, "req-1", pi.RequestID, "RequestID")
	assert.Equal(t, "req-1", pi.RequestRef, "RequestRef")
	assert.Equal(t, "content_inspection", pi.Category, "Category")
	assert.Equal(t, "agentsession:default/c1-abc#approve", pi.ApproverSubject, "ApproverSubject")
	assert.Equal(t, "Possible prompt injection — web_fetch output", pi.Summary, "Summary = Lead")

	// C-1 invariant: the park handler writes no PHASE-deriving condition —
	// phase=AwaitingDecision still comes from the runner's signed lifecycle
	// projection, independent of this handler. It DOES restore the parallel
	// OBSERVABLE condition its category declares (Category.PendingCondition), the
	// surface the deleted typed handlers always wrote. content_inspection declares
	// ContentInspectionApprovalPending, so the parked session carries it True.
	ciCond := conditions.Find(got.Status.Conditions,
		spiceboxv1alpha1.AgentSessionConditionContentInspectionApprovalPending)
	require.NotNil(t, ciCond,
		"content_inspection park must set its observable ContentInspectionApprovalPending condition")
	assert.Equal(t, metav1.ConditionTrue, ciCond.Status,
		"ContentInspectionApprovalPending=True while the interaction is parked")

	// Re-emitted on OUT for the generic renderer.
	var sawOut bool
	for _, s := range natsRec.subjects {
		if strings.HasSuffix(s, ".out.interaction_request") {
			sawOut = true
		}
	}
	assert.True(t, sawOut, "must re-emit interaction_request on OUT; subjects=%v", natsRec.subjects)
}

// TestHandleInteractionRequest_DedupsOnRequestID: the runner re-publishes an
// outstanding request on restart; the same RequestID must not add a second
// PendingInteractions entry.
func TestHandleInteractionRequest_DedupsOnRequestID(t *testing.T) {
	registerContentInspectionCategory(t)
	cli := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	sessKey := sessKeyForFixture()
	p := newTestPipeline(t, cli, &fakeAuthz{}, &fakeNATS{})

	env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name,
		channelevents.KindInteractionRequest, ciInteractionRequest("req-1"))
	require.NoError(t, err)

	require.NoError(t, p.HandleInteractionRequest(context.Background(), env), "first park")
	require.NoError(t, p.HandleInteractionRequest(context.Background(), env), "runner-restart re-publish")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), sessKey, &got))
	assert.Len(t, got.Status.PendingInteractions, 1, "dedup on RequestID: no duplicate entry")
}

// TestHandleInteractionApplied_ClearsOnTimeout: the runner's gate-side timeout
// watcher publishes interaction_applied(expired) on IN; this clears the durable
// park record so it doesn't leak.
func TestHandleInteractionApplied_ClearsOnTimeout(t *testing.T) {
	registerContentInspectionCategory(t)
	cli := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	sessKey := sessKeyForFixture()
	p := newTestPipeline(t, cli, &fakeAuthz{}, &fakeNATS{})

	seedPendingInteraction(t, cli, sessKey, spiceboxv1alpha1.PendingInteraction{
		RequestID: "req-1", RequestRef: "req-1", Category: "content_inspection",
		RequestedAt: metav1.Now(),
	})

	applied := channelevents.InteractionAppliedPayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name},
		Category:        "content_inspection",
		RequestRef:      "req-1",
		Outcome:         channelevents.OutcomeExpired,
	}
	env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name,
		channelevents.KindInteractionApplied, applied)
	require.NoError(t, err)

	require.NoError(t, p.HandleInteractionApplied(context.Background(), env))

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), sessKey, &got))
	assert.Empty(t, got.Status.PendingInteractions, "timeout applied clears the entry")
}

// TestHandleInteractionApplied_ConflictNeverStrandsPendingCondition: a timed-out
// approval whose status clear collides with other writers must still end with
// the entry gone AND its observable condition False. The clear used to be two
// writes; when the condition write lost all of WriteOwned's conflict retries
// the entry removal had already landed, a retry found no entry and no-op'd, and
// the session showed ContentInspectionApprovalPending=True with nothing pending
// for good. Here every optimistic-locked write but the last one the clear is
// allowed conflicts, and the handler has to keep redoing the clear.
func TestHandleInteractionApplied_ConflictNeverStrandsPendingCondition(t *testing.T) {
	registerContentInspectionCategory(t)
	const cond = spiceboxv1alpha1.AgentSessionConditionContentInspectionApprovalPending
	sessKey := sessKeyForFixture()

	var conflictsLeft atomic.Int32
	cli := interceptor.NewClient(
		newFakeK8sClientWithExistingSession(t, "U_ALICE").(client.WithWatch),
		interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				data, derr := patch.Data(obj)
				require.NoError(t, derr, "compute patch bytes")
				// Only an optimistic-locked patch can conflict.
				if strings.Contains(string(data), `"resourceVersion"`) && conflictsLeft.Add(-1) >= 0 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "agentsessions"}, obj.GetName(),
						errors.New("the object has been modified"))
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		})
	p := newTestPipeline(t, cli, &fakeAuthz{}, &fakeNATS{})

	// Park through the production handler so the entry and its True condition
	// are exactly what a real request leaves behind.
	parkEnv, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name,
		channelevents.KindInteractionRequest, ciInteractionRequest("req-1"))
	require.NoError(t, err)
	require.NoError(t, p.HandleInteractionRequest(context.Background(), parkEnv), "park the request")
	var parked spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), sessKey, &parked))
	require.Len(t, parked.Status.PendingInteractions, 1, "request parked")
	require.True(t, meta.IsStatusConditionTrue(parked.Status.Conditions, cond), "pending condition True while parked")

	conflictsLeft.Store(int32(approvalStatusBackoff.Steps - 1))

	env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name,
		channelevents.KindInteractionApplied, channelevents.InteractionAppliedPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name},
			Category:        "content_inspection",
			RequestRef:      "req-1",
			Outcome:         channelevents.OutcomeExpired,
		})
	require.NoError(t, err)
	require.NoError(t, p.HandleInteractionApplied(context.Background(), env),
		"a clear that collides must be redone, not abandoned")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), sessKey, &got))
	assert.Empty(t, got.Status.PendingInteractions, "timeout applied clears the entry")
	assert.False(t, meta.IsStatusConditionTrue(got.Status.Conditions, cond),
		"the pending condition must not outlive the last pending entry")
}

// pendingInteractionIDs lists the request ids parked on sess, in queue order.
func pendingInteractionIDs(sess *spiceboxv1alpha1.AgentSession) []string {
	ids := make([]string, 0, len(sess.Status.PendingInteractions))
	for _, pi := range sess.Status.PendingInteractions {
		ids = append(ids, pi.RequestID)
	}
	return ids
}

// parkContentInspection parks reqID through the production park handler.
func parkContentInspection(t *testing.T, p *Pipeline, reqID string) {
	t.Helper()
	key := sessKeyForFixture()
	env, err := channelevents.BuildEnvelope(key.Namespace, key.Name,
		channelevents.KindInteractionRequest, ciInteractionRequest(reqID))
	require.NoError(t, err)
	require.NoError(t, p.HandleInteractionRequest(context.Background(), env), "park %s", reqID)
}

// expireContentInspection reports reqID as timed out through the production
// timeout handler, which clears its pending entry.
func expireContentInspection(t *testing.T, p *Pipeline, reqID string) {
	t.Helper()
	key := sessKeyForFixture()
	env, err := channelevents.BuildEnvelope(key.Namespace, key.Name,
		channelevents.KindInteractionApplied, channelevents.InteractionAppliedPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: key.Namespace, Name: key.Name},
			Category:        "content_inspection",
			RequestRef:      reqID,
			Outcome:         channelevents.OutcomeExpired,
		})
	require.NoError(t, err)
	require.NoError(t, p.HandleInteractionApplied(context.Background(), env), "expire %s", reqID)
}

// TestHandleInteractionApplied_RequestParkedDuringClearSurvives: resolving one
// approval must not drop another that was raised while the resolution was
// being written. The clear computes "queue empty, condition False" from the
// session it read; when req-2 is parked before that write lands, the write
// used to be re-sent as it was under a newer resourceVersion — replacing the
// queue wholesale, so req-2 vanished and the session said nothing was pending
// while a human was still being asked. The clear must instead be redone from a
// fresh read: req-1 gone, req-2 kept, condition True.
func TestHandleInteractionApplied_RequestParkedDuringClearSurvives(t *testing.T) {
	registerContentInspectionCategory(t)
	const cond = spiceboxv1alpha1.AgentSessionConditionContentInspectionApprovalPending
	sessKey := sessKeyForFixture()

	inner := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	other := newTestPipeline(t, inner, &fakeAuthz{}, &fakeNATS{})
	parkContentInspection(t, other, "req-1")

	cli := collideOnFirstStatusPatch(t, inner, func(client.Client) {
		parkContentInspection(t, other, "req-2")
	})
	p := newTestPipeline(t, cli, &fakeAuthz{}, &fakeNATS{})
	expireContentInspection(t, p, "req-1")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, inner.Get(context.Background(), sessKey, &got))
	assert.Equal(t, []string{"req-2"}, pendingInteractionIDs(&got),
		"the resolved request is cleared and the one parked meanwhile is kept")
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, cond),
		"the pending condition must stay True while a request is still waiting on a human")
}

// TestHandleInteractionRequest_ConcurrentQueueChangeIsNotOverwritten is the
// same race from the park side: a request being parked appends to the queue it
// read, and must not put that stale queue back over a change that landed in
// between — neither dropping a request parked meanwhile nor resurrecting one
// resolved meanwhile.
func TestHandleInteractionRequest_ConcurrentQueueChangeIsNotOverwritten(t *testing.T) {
	const cond = spiceboxv1alpha1.AgentSessionConditionContentInspectionApprovalPending

	cases := []struct {
		name string
		// during is the other writer, landing between this park's read and write.
		during      func(t *testing.T, other *Pipeline)
		wantPending []string
	}{
		{
			name:        "another request parked meanwhile: both are pending",
			during:      func(t *testing.T, other *Pipeline) { parkContentInspection(t, other, "req-2") },
			wantPending: []string{"req-0", "req-2", "req-1"},
		},
		{
			name:        "another request resolved meanwhile: it stays resolved and this one is pending",
			during:      func(t *testing.T, other *Pipeline) { expireContentInspection(t, other, "req-0") },
			wantPending: []string{"req-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registerContentInspectionCategory(t)
			sessKey := sessKeyForFixture()
			inner := newFakeK8sClientWithExistingSession(t, "U_ALICE")
			other := newTestPipeline(t, inner, &fakeAuthz{}, &fakeNATS{})
			parkContentInspection(t, other, "req-0")

			cli := collideOnFirstStatusPatch(t, inner, func(client.Client) { tc.during(t, other) })
			natsRec := &fakeNATS{}
			p := newTestPipeline(t, cli, &fakeAuthz{}, natsRec)
			parkContentInspection(t, p, "req-1")

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, inner.Get(context.Background(), sessKey, &got))
			assert.Equal(t, tc.wantPending, pendingInteractionIDs(&got), "pending queue")
			c := meta.FindStatusCondition(got.Status.Conditions, cond)
			require.NotNil(t, c, "pending condition present")
			assert.Equal(t, metav1.ConditionTrue, c.Status, "a request is pending")
			assert.Contains(t, c.Message, fmt.Sprintf("%d ", len(tc.wantPending)), "the count is taken from the queue as written")
			assert.NotEmpty(t, natsRec.subjects, "the prompt is delivered once its entry has landed")
		})
	}
}

// TestHandleInteractionRequest_ParkThatNeverLandsIsAnErrorAndDeliversNothing:
// when the park gives up, the prompt must not be re-emitted — an Approve
// button with no durable entry behind it — and the failure must reach the
// caller naming the session and the request.
func TestHandleInteractionRequest_ParkThatNeverLandsIsAnErrorAndDeliversNothing(t *testing.T) {
	registerContentInspectionCategory(t)
	withFastApprovalStatusBackoff(t)
	sessKey := sessKeyForFixture()
	inner := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	cli, patches := conflictStatusPatches(t, inner, -1, nil)
	natsRec := &fakeNATS{}
	p := newTestPipeline(t, cli, &fakeAuthz{}, natsRec)

	env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name,
		channelevents.KindInteractionRequest, ciInteractionRequest("req-1"))
	require.NoError(t, err)
	err = p.HandleInteractionRequest(context.Background(), env)

	require.Error(t, err, "a park that never landed must be reported")
	assert.True(t, apierrors.IsConflict(err), "as the conflict it was; got %v", err)
	assert.ErrorContains(t, err, sessKey.String(), "naming the session")
	assert.ErrorContains(t, err, "req-1", "and the request")
	assert.Equal(t, approvalStatusBackoff.Steps, int(patches.Load()), "after the bounded number of attempts")
	assert.Empty(t, natsRec.subjects, "no prompt may be delivered without its durable entry")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, inner.Get(context.Background(), sessKey, &got))
	assert.Empty(t, got.Status.PendingInteractions, "nothing was written")
}

// TestHandleInteractionDecision_ClearsDurablePendingInteraction: a resolved
// decision on a parked content_inspection request must clear the durable
// Status.PendingInteractions entry HandleInteractionRequest wrote, not only
// tombstone the parked_prompt record. Without this every parking approval
// category leaks a stranded PendingInteractions entry per successful decision.
func TestHandleInteractionDecision_ClearsDurablePendingInteraction(t *testing.T) {
	registerContentInspectionCategory(t)
	channelinteractions.Bind("content_inspection", ApprovalDecisionHandler)

	cli := newFakeK8sClientWithExistingSession(t, "U_ALICE")
	sessKey := sessKeyForFixture()
	authz := &fakeAuthz{checkApproveResult: true}
	natsRec := &fakeNATS{}
	p := newTestPipeline(t, cli, authz, natsRec)
	mem := newTestMemory(t)
	p.Mem = mem

	seedPendingInteraction(t, cli, sessKey, spiceboxv1alpha1.PendingInteraction{
		RequestID: "req-1", RequestRef: "req-1", Category: "content_inspection",
		RequestedAt: metav1.Now(),
	})
	approver := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_ALICE", Email: "alice@example.com"}
	notePendingInteractionRequest(t, mem, sessKey, "content_inspection", "req-1", approversFixtureRequest(approver))

	env := mustBuildInteractionDecision(t, sessKey, "content_inspection", "req-1", "approve", approver)
	require.NoError(t, p.HandleInteractionDecision(context.Background(), env), "HandleInteractionDecision")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), sessKey, &got))
	assert.Empty(t, got.Status.PendingInteractions, "decision must clear the durable PendingInteractions entry")
}

// TestHandleInteractionRequest_ExpiredOnArrivalIsNeitherParkedNorReEmitted: a
// request whose deadline passed before channelsd got it (a lagging IN leg, or a
// runner re-publishing after a restart) must not mark the session as awaiting a
// decision its producer already stopped waiting for. The boundary is the shared
// inclusive rule: at the deadline is already expired.
func TestHandleInteractionRequest_ExpiredOnArrivalIsNeitherParkedNorReEmitted(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		expiresAt time.Time
		wantPark  bool
	}{
		{name: "deadline passed: not parked, not re-emitted", expiresAt: now.Add(-time.Minute), wantPark: false},
		{name: "exactly at deadline: not parked, not re-emitted", expiresAt: now, wantPark: false},
		{name: "deadline ahead: parked and re-emitted", expiresAt: now.Add(time.Minute), wantPark: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registerContentInspectionCategory(t)
			cli := newFakeK8sClientWithExistingSession(t, "U_ALICE")
			sessKey := sessKeyForFixture()
			natsRec := &fakeNATS{}
			p := newTestPipeline(t, cli, &fakeAuthz{}, natsRec)
			p.Now = func() time.Time { return now }

			pl := ciInteractionRequest("req-1")
			pl.ExpiresAt = &tc.expiresAt
			env, err := channelevents.BuildEnvelope(sessKey.Namespace, sessKey.Name, channelevents.KindInteractionRequest, pl)
			require.NoError(t, err)

			require.NoError(t, p.HandleInteractionRequest(context.Background(), env),
				"an expired request is not an error: nothing failed, there is just nothing left to ask")

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, cli.Get(context.Background(), sessKey, &got))
			var reEmitted bool
			for _, s := range natsRec.subjects {
				if strings.HasSuffix(s, ".out.interaction_request") {
					reEmitted = true
				}
			}
			if tc.wantPark {
				assert.Len(t, got.Status.PendingInteractions, 1)
				assert.True(t, reEmitted, "a live request is re-emitted for the renderer")
			} else {
				assert.Empty(t, got.Status.PendingInteractions, "an expired request must not park the session")
				assert.False(t, reEmitted, "an expired request must not be re-emitted; subjects=%v", natsRec.subjects)
			}
		})
	}
}
