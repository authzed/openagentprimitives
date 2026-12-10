package approval_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz/guardian/approval"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

const typedAnswer = "ZQ7731-TYPED-LOGIN-CODE"

// await starts an Await for requestID and returns a channel carrying its
// decision. It returns once the request is registered, so a Deliver that
// follows cannot race the registration.
func await(t *testing.T, orch *approval.Orchestrator, requestID string) <-chan approval.Decision {
	t.Helper()
	registered := make(chan struct{})
	out := make(chan approval.Decision, 1)
	go func() {
		d, err := orch.Await(context.Background(), approval.Request{
			RequestID: requestID,
			OnPublish: func(context.Context) error { close(registered); return nil },
		})
		if err == nil {
			out <- d
		}
	}()
	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("Await never registered the request")
	}
	return out
}

func decided(t *testing.T, ch <-chan approval.Decision) approval.Decision {
	t.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("no decision was delivered")
		return approval.Decision{}
	}
}

// A decision that says a typed answer was supplied reaches its waiter with the
// answer, whichever of the two messages arrives first. They travel on
// different subscriptions, so either order is real.
func TestOrchestrator_JoinsATypedAnswerToItsDecision(t *testing.T) {
	approvedWithAnswer := approval.Decision{Approved: true, ApproverID: "alice", ResponseSupplied: true}

	t.Run("answer first, then the decision", func(t *testing.T) {
		orch := approval.New()
		ch := await(t, orch, "req-1")
		orch.DeliverResponse("req-1", typedAnswer)
		orch.DeliverDecision("req-1", approvedWithAnswer)

		d := decided(t, ch)
		assert.True(t, d.Approved)
		assert.Equal(t, typedAnswer, d.Response)
	})

	t.Run("decision first: it is held until the answer catches up", func(t *testing.T) {
		orch := approval.New()
		ch := await(t, orch, "req-1")
		orch.DeliverDecision("req-1", approvedWithAnswer)
		select {
		case <-ch:
			t.Fatal("a decision whose answer is on its way must not be delivered without it")
		case <-time.After(50 * time.Millisecond):
		}
		orch.DeliverResponse("req-1", typedAnswer)

		d := decided(t, ch)
		assert.Equal(t, typedAnswer, d.Response)
	})

	t.Run("a decision with no answer supplied is never held", func(t *testing.T) {
		orch := approval.New()
		ch := await(t, orch, "req-1")
		orch.DeliverDecision("req-1", approval.Decision{Approved: true, ApproverID: "alice"})

		d := decided(t, ch)
		assert.True(t, d.Approved)
		assert.Empty(t, d.Response)
	})
}

// The restart case. A waiter that resumes on a replayed decision is told an
// answer was supplied, and no answer ever comes: the live message was sent
// once, to a process that is gone. After a bounded wait the decision is
// delivered WITHOUT the answer, and the two facts together (supplied, absent)
// are how the waiter knows to report it lost.
func TestOrchestrator_AnAnswerThatNeverArrivesIsReportedAbsent(t *testing.T) {
	orch := approval.New()
	orch.SetResponseGrace(30 * time.Millisecond)
	ch := await(t, orch, "req-1")

	orch.DeliverDecision("req-1", approval.Decision{Approved: true, ApproverID: "alice", ResponseSupplied: true})

	d := decided(t, ch)
	assert.True(t, d.Approved)
	assert.True(t, d.ResponseSupplied)
	assert.Empty(t, d.Response, "the waiter must see that the answer is missing")
}

// The Orchestrator holds a typed answer only for a request it is waiting on,
// and only until that wait ends. An answer for anything else is dropped unread.
func TestOrchestrator_KeepsNoAnswerItHasNoWaiterFor(t *testing.T) {
	t.Run("an answer for a request nobody awaits is not kept for a later waiter", func(t *testing.T) {
		orch := approval.New()
		orch.SetResponseGrace(30 * time.Millisecond)
		orch.DeliverResponse("req-1", typedAnswer)

		ch := await(t, orch, "req-1")
		orch.DeliverDecision("req-1", approval.Decision{Approved: true, ResponseSupplied: true})

		assert.Empty(t, decided(t, ch).Response, "an answer that arrived before anyone was waiting must be gone")
	})

	t.Run("an answer its waiter never took does not survive the wait", func(t *testing.T) {
		orch := approval.New()
		orch.SetResponseGrace(30 * time.Millisecond)

		ctx, cancel := context.WithCancel(context.Background())
		registered := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = orch.Await(ctx, approval.Request{
				RequestID: "req-1",
				OnPublish: func(context.Context) error { close(registered); return nil },
			})
		}()
		<-registered
		orch.DeliverResponse("req-1", typedAnswer)
		cancel() // the waiter gives up before any decision arrives
		<-done

		// The same request id, awaited afresh, must not inherit the old answer.
		ch := await(t, orch, "req-1")
		orch.DeliverDecision("req-1", approval.Decision{Approved: true, ResponseSupplied: true})
		assert.Empty(t, decided(t, ch).Response)
	})
}

func responseEnvelope(t *testing.T, kind channelevents.Kind, payload any) []byte {
	t.Helper()
	env, err := channelevents.BuildEnvelope("ns", "s1", kind, payload)
	require.NoError(t, err)
	raw, err := json.Marshal(env)
	require.NoError(t, err)
	return raw
}

// DeliverResponseEnvelope is the one decoder of the live answer message. It
// accepts an answer only for a category that declares its response transient,
// and whatever it refuses, its error never quotes the answer: callers log it.
func TestOrchestrator_DeliverResponseEnvelope(t *testing.T) {
	valid := channelevents.InteractionResponsePayload{
		AgentSessionRef: channelevents.SessionRef{Namespace: "ns", Name: "s1"},
		Category:        categories.LoginHumanStep,
		RequestRef:      "req-1",
		Text:            typedAnswer,
	}

	t.Run("a valid message for a transient category is delivered", func(t *testing.T) {
		orch := approval.New()
		ch := await(t, orch, "req-1")
		require.NoError(t, orch.DeliverResponseEnvelope(responseEnvelope(t, channelevents.KindInteractionResponse, valid)))
		orch.DeliverDecision("req-1", approval.Decision{Approved: true, ResponseSupplied: true})
		assert.Equal(t, typedAnswer, decided(t, ch).Response)
	})

	refused := []struct {
		name string
		data func(t *testing.T) []byte
	}{
		{
			name: "a category that declares no response",
			data: func(t *testing.T) []byte {
				pl := valid
				pl.Category = categories.ToolApproval
				return responseEnvelope(t, channelevents.KindInteractionResponse, pl)
			},
		},
		{
			name: "an unknown category",
			data: func(t *testing.T) []byte {
				pl := valid
				pl.Category = "no_such_category"
				return responseEnvelope(t, channelevents.KindInteractionResponse, pl)
			},
		},
		{
			name: "the wrong envelope kind",
			data: func(t *testing.T) []byte {
				return responseEnvelope(t, channelevents.KindInteractionApplied, valid)
			},
		},
		{
			name: "no request ref",
			data: func(t *testing.T) []byte {
				pl := valid
				pl.RequestRef = ""
				return responseEnvelope(t, channelevents.KindInteractionResponse, pl)
			},
		},
		{
			name: "not an envelope at all",
			data: func(*testing.T) []byte { return []byte(`{"kind":` + typedAnswer) },
		},
	}
	for _, tc := range refused {
		t.Run(tc.name+": refused, and the error does not quote the answer", func(t *testing.T) {
			orch := approval.New()
			orch.SetResponseGrace(30 * time.Millisecond)
			ch := await(t, orch, "req-1")

			err := orch.DeliverResponseEnvelope(tc.data(t))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), typedAnswer)

			orch.DeliverDecision("req-1", approval.Decision{Approved: true, ResponseSupplied: true})
			assert.Empty(t, decided(t, ch).Response, "a refused message delivers nothing")
		})
	}
}

// A decision delivered twice while it is held for its typed answer — a replay
// of the retained resolution racing the live envelope — must not push an
// answerless copy to the waiter ahead of the answer. The duplicate is a no-op;
// the answer, when it arrives, is what the waiter gets.
func TestOrchestrator_DuplicateDecisionWhileHeldKeepsTheAnswer(t *testing.T) {
	supplied := approval.Decision{Approved: true, ApproverID: "alice", ResponseSupplied: true}

	t.Run("sequential duplicate", func(t *testing.T) {
		orch := approval.New()
		orch.SetResponseGrace(time.Minute)
		ch := await(t, orch, "req-dup")
		orch.DeliverDecision("req-dup", supplied)
		orch.DeliverDecision("req-dup", supplied)
		orch.DeliverResponse("req-dup", typedAnswer)
		assert.Equal(t, typedAnswer, decided(t, ch).Response)
	})

	t.Run("replay racing the live envelope", func(t *testing.T) {
		for i := 0; i < 200; i++ {
			orch := approval.New()
			orch.SetResponseGrace(time.Minute)
			ch := await(t, orch, "req-race")
			start := make(chan struct{})
			done := make(chan struct{}, 2)
			for j := 0; j < 2; j++ {
				go func() {
					<-start
					orch.DeliverDecision("req-race", supplied)
					done <- struct{}{}
				}()
			}
			close(start)
			<-done
			<-done
			orch.DeliverResponse("req-race", typedAnswer)
			require.Equal(t, typedAnswer, decided(t, ch).Response, "iteration %d", i)
		}
	})
}
