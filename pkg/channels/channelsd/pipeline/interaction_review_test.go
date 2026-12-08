package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// The decision pipe is what a channel kind asks before it shows somebody a
// pending request's private card.
var _ channelkinds.InteractionReviewer = (*Pipeline)(nil)

// TestReviewInteraction verifies the review answer comes from the same
// admission a decision click meets, and that asking decides nothing: no
// handler runs, nothing is published, and the request stays pending.
func TestReviewInteraction(t *testing.T) {
	approver := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_APPROVER", Email: "approver@example.com"}
	cases := []struct {
		name string
		// authorized is the standing check's answer for the clicker.
		authorized bool
		// stored says whether a durable record of the request exists.
		stored bool
		// resolveFirst decides the request before the review is asked.
		resolveFirst bool
		wantAllowed  bool
		wantClass    string
		wantRequest  bool
	}{
		{
			name:       "clicker may decide and the request is stored: allowed, with the request to show",
			authorized: true, stored: true,
			wantAllowed: true, wantRequest: true,
		},
		{
			name:       "clicker may decide but no request is stored: allowed, with nothing to show",
			authorized: true, stored: false,
			wantAllowed: true, wantRequest: false,
		},
		{
			name:       "clicker may not decide: refused as not authorized, no request handed back",
			authorized: false, stored: true,
			wantAllowed: false, wantClass: "not_authorized",
		},
		{
			name:       "request already resolved: refused as already resolved, no request handed back",
			authorized: true, stored: true, resolveFirst: true,
			wantAllowed: false, wantClass: "already_resolved",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registerInteractionCategory(t, channelinteractions.DecideApprovers)
			calls := 0
			channelinteractions.Bind(fixtureInteractionCategory,
				trackingHandler(&calls, channelinteractions.Outcome{Result: channelevents.OutcomeApproved}, nil))

			cli := newFakeK8sClientWithExistingSession(t, "U_APPROVER")
			sessKey := sessKeyForFixture()
			natsRec := &fakeNATS{}
			p := newTestPipeline(t, cli, &fakeAuthz{checkApproveResult: tc.authorized}, natsRec)
			// The resolved cache compares against the wall clock; see
			// TestHandleInteractionDecision_SecondDecision_IsSpectator.
			p.Now = func() time.Time { return time.Now() }
			mem := newTestMemory(t)
			p.Mem = mem
			if tc.stored {
				notePendingInteractionRequest(t, mem, sessKey, fixtureInteractionCategory, "req-1", approversFixtureRequest(approver))
			}
			if tc.resolveFirst {
				require.NoError(t, p.HandleInteractionDecision(context.Background(),
					mustBuildInteractionDecision(t, sessKey, fixtureInteractionCategory, "req-1", "approve", approver)),
					"resolve the request before reviewing it")
			}
			callsBefore, publishedBefore := calls, len(natsRec.subjects)
			pendingBefore := len(outstandingPrompts(t, p, sessKey))

			got, err := p.ReviewInteraction(context.Background(), channelkinds.InteractionReviewQuery{
				Session:    channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name},
				Category:   fixtureInteractionCategory,
				RequestRef: "req-1",
				Clicker:    approver,
			})
			require.NoError(t, err, "ReviewInteraction")

			assert.Equal(t, tc.wantAllowed, got.Allowed)
			assert.Equal(t, tc.wantClass, got.Class)
			assert.Equal(t, tc.wantRequest, got.Request != nil, "request handed back")
			if got.Request != nil {
				assert.Equal(t, "req-1", got.Request.RequestRef)
			}
			if !tc.wantAllowed {
				assert.NotEmpty(t, got.Reason, "a refusal says why")
			}
			assert.Equal(t, callsBefore, calls, "reviewing must never run the decision handler")
			assert.Equal(t, publishedBefore, len(natsRec.subjects), "reviewing must publish nothing")
			assert.Len(t, outstandingPrompts(t, p, sessKey), pendingBefore, "reviewing must leave the request as it was")
		})
	}
}

// TestReviewInteractionRefusesWhatItCannotCheck verifies the fail-closed
// edges: a review that cannot be tied to a registered category or a request
// is an error, never an allowance.
func TestReviewInteractionRefusesWhatItCannotCheck(t *testing.T) {
	registerInteractionCategory(t, channelinteractions.DecideApprovers)
	sessKey := sessKeyForFixture()
	p := newTestPipeline(t, newFakeK8sClientWithExistingSession(t, "U_APPROVER"), &fakeAuthz{checkApproveResult: true}, &fakeNATS{})
	p.Mem = newTestMemory(t)
	sess := channelevents.SessionRef{Namespace: sessKey.Namespace, Name: sessKey.Name}
	clicker := channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_APPROVER", Email: "approver@example.com"}

	cases := []struct {
		name  string
		query channelkinds.InteractionReviewQuery
	}{
		{
			name:  "unknown category: error",
			query: channelkinds.InteractionReviewQuery{Session: sess, Category: "no_such_category", RequestRef: "req-1", Clicker: clicker},
		},
		{
			name:  "missing request ref: error",
			query: channelkinds.InteractionReviewQuery{Session: sess, Category: fixtureInteractionCategory, Clicker: clicker},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.ReviewInteraction(context.Background(), tc.query)
			require.Error(t, err)
			assert.False(t, got.Allowed)
			assert.Nil(t, got.Request)
		})
	}
}
