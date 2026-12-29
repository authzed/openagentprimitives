package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
)

// typedCode is the secret the tests below feed through the decision pipe and
// then hunt for. Distinctive on purpose: nothing else in a fixture, a log line
// or an envelope can contain it by accident.
const typedCode = "ZQ7731-TYPED-LOGIN-CODE"

// registerResponseCategory registers the fixture category with the given
// response handling, as an approval the runner resumes on and whose resolution
// the pipe retains — the shape of the one production category that takes a
// typed answer.
func registerResponseCategory(t *testing.T, handling channelinteractions.ResponseHandling) {
	t.Helper()
	resetInteractions(t)
	channelinteractions.Register(channelinteractions.Category{
		Name:      fixtureInteractionCategory,
		Park:      spiceboxv1alpha1.AgentSessionPhaseAwaitingDecision,
		Tone:      channelinteractions.ToneRoutine,
		Deciders:  channelinteractions.DecideApprovers,
		Resurface: channelinteractions.ResurfaceCached,
		Resume:    channelinteractions.ResumeApproval,
		Response:  handling,
	})
}

// passResponseOnApprove is a handler shaped like the login-code one: it
// approves and passes the decider's typed answer on to the pipe.
func passResponseOnApprove(seen *channelinteractions.Decision) channelinteractions.DecisionHandler {
	return func(_ context.Context, d channelinteractions.Decision) (channelinteractions.Outcome, error) {
		*seen = d
		return channelinteractions.Outcome{Result: channelevents.OutcomeApproved, Response: d.Response}, nil
	}
}

// logCapture collects every line the pipe logs through the context logger,
// rendered with all of its key/value pairs.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) context() context.Context {
	logger := funcr.New(func(prefix, args string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lines = append(c.lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 10})
	return log.IntoContext(context.Background(), logger)
}

func (c *logCapture) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

// responseFixture is one pipeline wired to stores the test can read back in
// full: the memory backend (every scope, every kind), the Kubernetes client,
// the bus recorder and the log.
// recordingBackend keeps every entry ever written through it, as written. That
// is a stronger thing to search than what the store holds at the end: a record
// that briefly held the answer and was later overwritten is still caught.
type recordingBackend struct {
	memory.Backend
	mu     sync.Mutex
	writes []memory.Entry
}

func (b *recordingBackend) Put(ctx context.Context, e memory.Entry) error {
	b.mu.Lock()
	b.writes = append(b.writes, e)
	b.mu.Unlock()
	return b.Backend.Put(ctx, e)
}

func (b *recordingBackend) written() []memory.Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]memory.Entry(nil), b.writes...)
}

type responseFixture struct {
	backend  *recordingBackend
	mem      memory.Memory
	cli      client.Client
	sessKey  client.ObjectKey
	approver channelevents.ExternalIdentity
}

func newResponseFixture(t *testing.T) responseFixture {
	t.Helper()
	backend := &recordingBackend{Backend: inmem.NewBackend()}
	f := responseFixture{
		backend:  backend,
		mem:      sysApproved{inner: memory.NewLocal(backend)},
		cli:      newFakeK8sClientWithExistingSession(t, "U_ALICE"),
		sessKey:  sessKeyForFixture(),
		approver: channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_ALICE", Email: "alice@example.com"},
	}
	notePendingInteractionRequest(t, f.mem, f.sessKey, fixtureInteractionCategory, "req-1", approversFixtureRequest(f.approver))
	return f
}

// pipeline builds a fresh Pipeline over the fixture's durable stores, with its
// own bus recorder. Building a second one is a channelsd restart: the stores
// persist and every piece of live state (the resolved cache, the locks) is gone.
func (f responseFixture) pipeline(t *testing.T, authorized bool) (*Pipeline, *fakeNATS) {
	t.Helper()
	natsRec := &fakeNATS{}
	p := newTestPipeline(t, f.cli, &fakeAuthz{checkApproveResult: authorized}, natsRec)
	p.Mem = f.mem
	// The resolved cache ages entries against the wall clock, so stamp them
	// with it: the fixture's fixed Now would read back as already expired.
	p.Now = time.Now
	return p, natsRec
}

func (f responseFixture) decision(t *testing.T, responseText string) channelevents.Envelope {
	t.Helper()
	env, err := channelevents.BuildEnvelope(f.sessKey.Namespace, f.sessKey.Name,
		channelevents.KindInteractionDecision,
		channelevents.InteractionDecisionPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: f.sessKey.Namespace, Name: f.sessKey.Name},
			Category:        fixtureInteractionCategory,
			RequestRef:      "req-1",
			ActionID:        "approve",
			Decider:         f.approver,
			ResponseRef:     "https://hooks.slack.example/req-1",
			ResponseText:    responseText,
		})
	require.NoError(t, err, "build interaction decision envelope")
	return env
}

// durableRecords renders everything written to the fixture's stores: every
// memory entry ever put, in every scope and kind, and every AgentSession with
// its status and annotations. This is what survives a restart, and so what a secret must not
// be in.
func (f responseFixture) durableRecords(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	entries := f.backend.written()
	require.NotEmpty(t, entries, "the fixture must have durable records to search, or the search proves nothing")
	for _, e := range entries {
		raw, err := json.Marshal(e)
		require.NoError(t, err)
		out.Write(raw)
		out.WriteByte('\n')
		// Content is JSON inside JSON: also search it unescaped.
		out.Write(e.Content)
		out.WriteByte('\n')
	}
	var sessions spiceboxv1alpha1.AgentSessionList
	require.NoError(t, f.cli.List(context.Background(), &sessions))
	raw, err := json.Marshal(sessions)
	require.NoError(t, err)
	out.Write(raw)
	return out.String()
}

// published splits what a pipeline put on the bus into the one subject a typed
// answer may travel on and everything else.
func published(natsRec *fakeNATS) (responses []string, everythingElse string) {
	var rest strings.Builder
	for i, subject := range natsRec.subjects {
		if strings.HasSuffix(subject, ".in."+string(channelevents.KindInteractionResponse)) {
			responses = append(responses, string(natsRec.payloads[i]))
			continue
		}
		rest.WriteString(subject)
		rest.WriteByte(' ')
		rest.Write(natsRec.payloads[i])
		rest.WriteByte('\n')
	}
	return responses, rest.String()
}

// The claim: a typed answer for a category that declares it transient reaches
// the runner on one live message and is nowhere else — not on the applied
// envelope either leg carries, not in any record that outlives the process,
// not in a log line — and stays that way after a restart replays the retained
// resolution.
func TestTypedResponse_Transient_IsDeliveredOnceAndKeptNowhere(t *testing.T) {
	registerResponseCategory(t, channelinteractions.ResponseTransient)
	var seen channelinteractions.Decision
	channelinteractions.Bind(fixtureInteractionCategory, passResponseOnApprove(&seen))

	f := newResponseFixture(t)
	p, natsRec := f.pipeline(t, true)
	logs := &logCapture{}

	require.NoError(t, p.HandleInteractionDecision(logs.context(), f.decision(t, typedCode)))

	// The handler was given the answer, and only through the dedicated field.
	assert.Equal(t, typedCode, seen.Response, "the request's own handler receives the typed answer")
	assert.Empty(t, seen.Payload.ResponseText, "and the decision payload it is handed has been scrubbed of it")

	// It left on exactly one message, to the runner.
	responses, rest := published(natsRec)
	require.Len(t, responses, 1, "the answer travels on exactly one message")
	var env channelevents.Envelope
	require.NoError(t, json.Unmarshal([]byte(responses[0]), &env))
	var resp channelevents.InteractionResponsePayload
	require.NoError(t, json.Unmarshal(env.Payload, &resp))
	assert.Equal(t, typedCode, resp.Text)
	assert.Equal(t, "req-1", resp.RequestRef)
	assert.Equal(t, fixtureInteractionCategory, resp.Category)

	// Nothing else on the bus has it: neither applied leg, no rejection.
	assert.NotContains(t, rest, typedCode, "no other published envelope may carry the typed answer")
	for _, leg := range []string{".in", ".out"} {
		applied := findInteractionAppliedPayload(t, natsRec, leg)
		assert.True(t, applied.ResponseSupplied, "the %s applied leg records that an answer was supplied", leg)
		assert.Equal(t, channelevents.OutcomeApproved, applied.Outcome)
	}
	// The answer is ahead of the applied envelope that resumes the runner.
	responseAt, appliedAt := -1, -1
	for i, subject := range natsRec.subjects {
		if strings.HasSuffix(subject, ".in."+string(channelevents.KindInteractionResponse)) {
			responseAt = i
		}
		if appliedAt < 0 && strings.HasSuffix(subject, ".out."+string(channelevents.KindInteractionApplied)) {
			appliedAt = i
		}
	}
	assert.Less(t, responseAt, appliedAt, "the answer is published before the applied envelope the runner resumes on")

	// No durable record has it, and no log line.
	assert.NotContains(t, f.durableRecords(t), typedCode, "no memory entry or session object may hold the typed answer")
	assert.NotContains(t, logs.all(), typedCode, "no log line may contain the typed answer")
	// Nor the pipe's own live cache of resolved decisions.
	cached, ok := p.resolvedCache.get(fixtureInteractionCategory, "req-1")
	require.True(t, ok)
	assert.NotContains(t, fmt.Sprintf("%+v", cached), typedCode)

	// The retained resolution says an answer was supplied, and that is all.
	rec, err := p.parkedPromptFor(context.Background(), f.sessKey.Namespace, f.sessKey.Name, "req-1")
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.True(t, rec.Resolved, "precondition: the resolution was retained")
	assert.Contains(t, string(rec.Resolution), `"responseSupplied":true`)

	t.Run("after a restart a replay of the resolution has no answer in it", func(t *testing.T) {
		// A new process over the same stores: every piece of live state is gone.
		restarted, natsAfter := f.pipeline(t, true)
		logsAfter := &logCapture{}

		// Mark the resolution as still owed to a reader, which is the state a
		// crash between retaining and delivering leaves, so the next click
		// re-delivers the retained outcome.
		stored, err := restarted.parkedPromptFor(context.Background(), f.sessKey.Namespace, f.sessKey.Name, "req-1")
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.NoError(t, restarted.deliverInteractionResolution(logsAfter.context(), *stored),
			"replay the retained resolution")
		// And a late click on the same request, carrying the code again as a
		// surface that had cached its form would.
		require.NoError(t, restarted.HandleInteractionDecision(logsAfter.context(), f.decision(t, typedCode)))

		responsesAfter, restAfter := published(natsAfter)
		assert.Empty(t, responsesAfter, "a resolved request delivers no answer: the late click is a spectator")
		assert.NotContains(t, restAfter, typedCode, "the replayed resolution and the rejection carry no answer")
		replayed := findInteractionAppliedPayload(t, natsAfter, ".out")
		assert.True(t, replayed.ResponseSupplied, "the replay still says an answer was supplied, so the runner reports it lost")
		assert.NotContains(t, f.durableRecords(t), typedCode)
		assert.NotContains(t, logsAfter.all(), typedCode)
	})
}

// A category that declares no response has a typed answer discarded before the
// decision is looked at: its handler never sees one, and nothing is published
// or kept. This is every category that existed before typed answers did.
func TestTypedResponse_UndeclaredCategory_IsDiscarded(t *testing.T) {
	registerResponseCategory(t, channelinteractions.ResponseNone)
	var seen channelinteractions.Decision
	channelinteractions.Bind(fixtureInteractionCategory, passResponseOnApprove(&seen))

	f := newResponseFixture(t)
	p, natsRec := f.pipeline(t, true)
	logs := &logCapture{}

	require.NoError(t, p.HandleInteractionDecision(logs.context(), f.decision(t, typedCode)))

	assert.Empty(t, seen.Response, "the handler of a category that declares no response is given none")
	assert.Empty(t, seen.Payload.ResponseText)
	responses, rest := published(natsRec)
	assert.Empty(t, responses, "nothing is delivered to the runner")
	assert.NotContains(t, rest, typedCode)
	assert.False(t, findInteractionAppliedPayload(t, natsRec, ".out").ResponseSupplied,
		"and the resolution does not claim an answer was supplied")
	assert.NotContains(t, f.durableRecords(t), typedCode)
	assert.NotContains(t, logs.all(), typedCode)
}

// A click that is refused must not leak the answer it carried: the rejection
// goes to the clicker's surface and the refusal is logged.
func TestTypedResponse_RejectedDecision_LeaksNothing(t *testing.T) {
	registerResponseCategory(t, channelinteractions.ResponseTransient)
	var seen channelinteractions.Decision
	channelinteractions.Bind(fixtureInteractionCategory, passResponseOnApprove(&seen))

	f := newResponseFixture(t)
	p, natsRec := f.pipeline(t, false) // the decider lacks standing
	logs := &logCapture{}

	require.NoError(t, p.HandleInteractionDecision(logs.context(), f.decision(t, typedCode)))

	assert.Empty(t, seen.Response, "the handler never ran")
	responses, rest := published(natsRec)
	assert.Empty(t, responses, "an unauthorized decider's answer is not delivered")
	assert.Contains(t, rest, string(channelevents.KindInteractionDecisionRejected), "precondition: the click was rejected")
	assert.NotContains(t, rest, typedCode)
	assert.NotContains(t, f.durableRecords(t), typedCode)
	assert.NotContains(t, logs.all(), typedCode)
}

// If the answer cannot be sent, the decision stops before anything is resolved:
// the request stays pending and can be answered again, rather than the runner
// resuming on an approval whose answer never left.
func TestTypedResponse_UndeliverableAnswer_ResolvesNothing(t *testing.T) {
	registerResponseCategory(t, channelinteractions.ResponseTransient)
	var seen channelinteractions.Decision
	channelinteractions.Bind(fixtureInteractionCategory, passResponseOnApprove(&seen))

	f := newResponseFixture(t)
	p, natsRec := f.pipeline(t, true)
	natsRec.failSubjectSuffix = ".in." + string(channelevents.KindInteractionResponse)
	logs := &logCapture{}

	err := p.HandleInteractionDecision(logs.context(), f.decision(t, typedCode))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), typedCode, "the error must not quote the answer")

	for _, subject := range natsRec.subjects {
		assert.NotContains(t, subject, string(channelevents.KindInteractionApplied), "nothing was resolved")
	}
	rec, perr := p.parkedPromptFor(context.Background(), f.sessKey.Namespace, f.sessKey.Name, "req-1")
	require.NoError(t, perr)
	require.NotNil(t, rec)
	assert.False(t, rec.Resolved, "the request is still pending")
	assert.NotContains(t, f.durableRecords(t), typedCode)
	assert.NotContains(t, logs.all(), typedCode)
}

// A handler that returns an answer for a category that does not declare one is
// refused: the declaration, not a handler, decides whether an answer has a
// transport.
func TestTypedResponse_HandlerCannotInventATransport(t *testing.T) {
	registerResponseCategory(t, channelinteractions.ResponseNone)
	channelinteractions.Bind(fixtureInteractionCategory,
		func(context.Context, channelinteractions.Decision) (channelinteractions.Outcome, error) {
			return channelinteractions.Outcome{Result: channelevents.OutcomeApproved, Response: typedCode}, nil
		})

	f := newResponseFixture(t)
	p, natsRec := f.pipeline(t, true)
	logs := &logCapture{}

	err := p.HandleInteractionDecision(logs.context(), f.decision(t, ""))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), typedCode)
	responses, rest := published(natsRec)
	assert.Empty(t, responses)
	assert.NotContains(t, rest, typedCode)
	assert.NotContains(t, f.durableRecords(t), typedCode)
	assert.NotContains(t, logs.all(), typedCode)
}
