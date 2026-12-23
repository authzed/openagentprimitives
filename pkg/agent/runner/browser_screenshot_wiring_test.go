package runner

// browser_screenshot_wiring_test.go is the TDD suite for Task 4's D-R3 wiring:
// capture + store + attach a redacted screenshot when a BROWSER interaction is
// published, best-effort and fail-closed, and NEVER for a non-browser
// interaction. It exercises both seams the wiring touches:
//
//   - The HOST-BUILDER seam: buildPlanGatePending (the web_host#act acting
//     approval) and buildLoginHumanStepPending (request_human_step's
//     login_human_step ask) attach payload.ScreenshotURL from h.captureScreenshot
//     when it is set and returns a non-nil ref, and leave it nil otherwise.
//   - The DISPATCH seam: executeToolContained sets host.captureScreenshot ONLY
//     when the dispatched tool.Tool implements browser.ScreenshotProvider with
//     a non-nil capturer (D-R3) — proven end to end through the real capture +
//     store path (storeScreenshotArtifact over a fake k8s client), a capture
//     error (ScreenshotURL stays empty, the ask still publishes, and the failure is
//     logged), and a plain tool that never captures at all.
//
// Required assertions (brief + D-R3 ruling):
//
//	(i)   a browser ask with a working capturer sets payload.ScreenshotURL
//	(ii)  a capture error leaves ScreenshotURL empty AND the interaction still
//	      publishes (never blocks the approval), with the failure logged
//	(iii) a non-browser tool never invokes any capturer at all

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	browsertool "github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/guardian/approval"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeCapturer is a stub browser.BrowserScreenshotCapturer: returns a scripted
// PNG or error and counts calls, so a test can prove it was (or was never)
// invoked.
type fakeCapturer struct {
	mu    sync.Mutex
	calls int
	png   []byte
	err   error
}

func (f *fakeCapturer) CaptureRedacted(_ context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.png, nil
}

func (f *fakeCapturer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// ---------------------------------------------------------------------------
// Host-builder seam: buildPlanGatePending / buildLoginHumanStepPending
// ---------------------------------------------------------------------------

// TestBuildPlanGatePending_AttachesScreenshot_WhenCaptureSucceeds proves the
// web_host#act acting-approval card carries the screenshot the host's
// captureScreenshot closure returns.
func TestBuildPlanGatePending_AttachesScreenshot_WhenCaptureSucceeds(t *testing.T) {
	var published channelevents.Envelope
	h := planGateHost(t, &published)
	var calls int
	var gotRequest string
	h.captureScreenshot = func(_ context.Context, requestRef string) (string, string) {
		calls++
		gotRequest = requestRef
		return "https://webd.example/interaction-screenshot?request=" + requestRef + "&session=ns%2Fs", ""
	}

	reqID, err := h.PublishApproval(context.Background(), planPhaseAsk())
	require.NoError(t, err)
	pa, ok := h.pending().m[reqID]
	require.True(t, ok)
	require.NoError(t, pa.onPublish(context.Background()))

	assert.Equal(t, 1, calls, "the plan_phase builder must call captureScreenshot exactly once")
	assert.Equal(t, reqID, gotRequest, "the screenshot is taken for this very request")
	payload := decodeInteractionRequest(t, published)
	assert.Equal(t, "https://webd.example/interaction-screenshot?request="+reqID+"&session=ns%2Fs", payload.ScreenshotURL,
		"the payload carries the request's link")
}

// TestBuildPlanGatePending_NoScreenshot_WhenCaptureReturnsNil proves a capture
// that resolved to nil (the real closure already logged why) leaves
// ScreenshotURL unset — and the card still publishes.
func TestBuildPlanGatePending_NoScreenshot_WhenCaptureReturnsNil(t *testing.T) {
	var published channelevents.Envelope
	h := planGateHost(t, &published)
	h.captureScreenshot = func(context.Context, string) (string, string) {
		return "", "Not available: the page could not be captured."
	}

	reqID, err := h.PublishApproval(context.Background(), planPhaseAsk())
	require.NoError(t, err)
	pa, ok := h.pending().m[reqID]
	require.True(t, ok)
	require.NoError(t, pa.onPublish(context.Background()), "a nil screenshot must never block the publish")

	payload := decodeInteractionRequest(t, published)
	assert.Empty(t, payload.ScreenshotURL)
	var note string
	for _, f := range payload.Fields {
		if f.Label == screenshotUnavailableLabel {
			note = f.Value
		}
	}
	assert.Equal(t, "Not available: the page could not be captured.", note, "the card says no screenshot is available")
}

// TestBuildPlanGatePending_NoScreenshot_WhenCaptureScreenshotUnset proves the
// browser-only gate at the builder: a host built for a non-browser call never
// has captureScreenshot set (executeToolContained leaves it nil), so the
// builder attempts no capture at all.
func TestBuildPlanGatePending_NoScreenshot_WhenCaptureScreenshotUnset(t *testing.T) {
	var published channelevents.Envelope
	h := planGateHost(t, &published) // h.captureScreenshot left nil, as for any non-browser call

	reqID, err := h.PublishApproval(context.Background(), planPhaseAsk())
	require.NoError(t, err)
	pa, ok := h.pending().m[reqID]
	require.True(t, ok)
	require.NoError(t, pa.onPublish(context.Background()))

	payload := decodeInteractionRequest(t, published)
	assert.Empty(t, payload.ScreenshotURL)
}

// TestBuildLoginHumanStepPending_AttachesScreenshot_WhenCaptureSucceeds mirrors
// the plan_phase case for request_human_step's login_human_step ask — the
// OTHER browser-sourced publish site D-R3 unifies via captureBrowserScreenshotFn.
func TestBuildLoginHumanStepPending_AttachesScreenshot_WhenCaptureSucceeds(t *testing.T) {
	var published channelevents.Envelope
	l := loginHumanStepLoop(approval.New(), func(_, _ string, env channelevents.Envelope) { published = env })
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})
	h.captureScreenshot = func(_ context.Context, requestRef string) (string, string) {
		return "https://webd.example/interaction-screenshot?request=" + requestRef + "&session=ns%2Fs", ""
	}

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("approve the push"))
	require.NoError(t, err)
	pa, ok := h.pending().m[reqID]
	require.True(t, ok)
	require.NoError(t, pa.onPublish(context.Background()))

	payload := decodeInteractionRequest(t, published)
	assert.Equal(t, "https://webd.example/interaction-screenshot?request="+reqID+"&session=ns%2Fs", payload.ScreenshotURL,
		"a working capturer must attach the request's link to the login_human_step card")
}

// TestBuildLoginHumanStepPending_NoScreenshot_WhenCaptureScreenshotUnset proves
// the same browser-only gate for the login_human_step ask.
func TestBuildLoginHumanStepPending_NoScreenshot_WhenCaptureScreenshotUnset(t *testing.T) {
	var published channelevents.Envelope
	l := loginHumanStepLoop(approval.New(), func(_, _ string, env channelevents.Envelope) { published = env })
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("approve the push"))
	require.NoError(t, err)
	pa, ok := h.pending().m[reqID]
	require.True(t, ok)
	require.NoError(t, pa.onPublish(context.Background()))

	payload := decodeInteractionRequest(t, published)
	assert.Empty(t, payload.ScreenshotURL)
}

// ---------------------------------------------------------------------------
// Dispatch seam: executeToolContained's browser.ScreenshotProvider wiring
// ---------------------------------------------------------------------------

// fakeBrowserDispatchTool is a fakeDispatchTool that ALSO implements
// browser.ScreenshotProvider, standing in for a real *browserTool (whose
// ScreenshotCapturer() returns its live *Session) without pulling in chromedp.
type fakeBrowserDispatchTool struct {
	fakeDispatchTool
	capturer browsertool.BrowserScreenshotCapturer
}

func (f *fakeBrowserDispatchTool) ScreenshotCapturer() browsertool.BrowserScreenshotCapturer {
	return f.capturer
}

var _ browsertool.ScreenshotProvider = (*fakeBrowserDispatchTool)(nil)

// screenshotAskHook publishes a fixed plan_phase ApprovalAsk at PreToolCall —
// the same host.PublishApproval → buildPlanGatePending machinery the real
// plan-gate hook drives, without reproducing its ceiling/slot logic, since
// this suite only cares whether the published payload's Screenshot field
// reflects what executeToolContained wired onto the host. The ask's own
// Timeout is set short so AwaitDecision resolves (as a fail-closed timeout)
// quickly — the test only inspects what was PUBLISHED, not the outcome.
type screenshotAskHook struct{}

func (screenshotAskHook) Name() string             { return "test_screenshot_ask_hook" }
func (screenshotAskHook) Points() []pipeline.Point { return []pipeline.Point{pipeline.PreToolCall} }
func (screenshotAskHook) Eval(_ context.Context, in pipeline.Input) pipeline.Decision {
	if in.Point != pipeline.PreToolCall {
		return pipeline.Decision{}
	}
	ask := planPhaseAsk()
	ask.Timeout = 20 * time.Millisecond
	return pipeline.Decision{Verdict: pipeline.Allow, Approval: &ask}
}

// screenshotDispatchLoop builds a minimal Loop that can run executeToolContained
// through a plan_phase ask (resolving approvers and publishing), with Client
// wired to a fake k8s client so the full capture→store→attach path can
// complete (storeScreenshotArtifact creates an ArtifactRender CR).
func screenshotDispatchLoop(t *testing.T, tools []tool.Tool, published *channelevents.Envelope) *Loop {
	t.Helper()
	sessObj := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s", UID: "uid-s"}}
	c := fake.NewClientBuilder().WithScheme(browserScreenshotTestScheme(t)).WithObjects(sessObj).Build()
	store := blobstore.NewMem()
	t.Cleanup(func() { _ = store.Close() })
	l := &Loop{
		// The operator's store-and-record step, over a fake API server and an
		// in-memory artifact store.
		ScreenshotStore: operatorScreenshotStore{c: c, store: store},
		Tools:           tools,
		SessionKey:      memory.NamespacedName{Namespace: "ns", Name: "s"},
		Status:          LocalStatusPatcher(),
		Approval:        approval.New(),
		ChannelKind:     "slack",
		AgentName:       "demo-agent",
		// A screenshot is captured only when its link can be built, which
		// needs webd's external URL.
		AgentSession: sessObj,
		WebdBaseURL:  func() string { return "https://webd.example" },
		Client:       c,
		SpiceDBLookupSubjects: func(_ context.Context, _, _ string) ([]string, error) {
			return []string{"user:owner@example.com"}, nil
		},
		InteractionRequestPublish: func(_ context.Context, _, _ string, env channelevents.Envelope) error {
			*published = env
			return nil
		},
	}
	reg := pipeline.NewRegistry()
	reg.Register(screenshotAskHook{}, 10)
	loopWithInjectedExecutor(t, l, reg)
	return l
}

// TestExecuteToolContained_AttachesScreenshot_ForScreenshotProviderToolWithWorkingCapturer
// is requirement (i): dispatching a tool that implements browser.ScreenshotProvider
// with a working capturer publishes a plan_phase ask whose payload carries the
// screenshot, through the REAL capture→store→attach path (no stubbed storage).
func TestExecuteToolContained_AttachesScreenshot_ForScreenshotProviderToolWithWorkingCapturer(t *testing.T) {
	cap := &fakeCapturer{png: bytes.Repeat([]byte{0xAB}, 128)} // well under the inline cap
	ft := &fakeBrowserDispatchTool{
		fakeDispatchTool: fakeDispatchTool{name: "browser_click", kind: tool.KindMCP, result: tool.Result{Content: "ok"}},
		capturer:         cap,
	}
	var published channelevents.Envelope
	l := screenshotDispatchLoop(t, []tool.Tool{ft}, &published)
	sess := &tool.SessionContext{Namespace: "ns", Name: "s"}

	_, _ = l.executeToolContained(context.Background(), sess, ft, "browser_click", json.RawMessage(`{}`), "tu-1", "", containParams{})

	assert.Equal(t, 1, cap.callCount(), "the dispatched tool's capturer must be invoked exactly once")
	payload := decodeInteractionRequest(t, published)
	require.NotEmpty(t, payload.ScreenshotURL, "a ScreenshotProvider tool with a working capturer must attach a screenshot link")
	assert.True(t, channelevents.ScreenshotURLNames(payload.ScreenshotURL, payload.AgentSessionRef, payload.RequestRef),
		"the link names this very request and nothing else")

	// The stored render is addressable only through the request: neither its
	// name nor its artifact id appears anywhere in what was published.
	var renders spiceboxv1alpha1.ArtifactRenderList
	require.NoError(t, l.Client.List(context.Background(), &renders))
	require.Len(t, renders.Items, 1, "one screenshot stored for the one ask")
	cr := renders.Items[0]
	assert.True(t, artifacts.IsInteractionScreenshotFor(&cr, "s", payload.RequestRef))
	envJSON, err := json.Marshal(published)
	require.NoError(t, err)
	assert.NotContains(t, string(envJSON), cr.Name, "the render's name never leaves the runner")
	if id := cr.Labels["artifact.agentprimitives.authzed.com/id"]; id != "" {
		assert.NotContains(t, string(envJSON), id, "nor its artifact id")
	}
	assert.Nil(t, cr.Spec.Payload, "the cluster object never holds the image bytes")
	assert.NotEmpty(t, cr.Spec.PayloadRef, "only a reference to where the store keeps them")
	crJSON, err := json.Marshal(cr)
	require.NoError(t, err)
	assert.NotContains(t, string(crJSON), base64.StdEncoding.EncodeToString(cap.png))
}

// operatorScreenshotStore runs the operator route's store-and-record step in
// process.
type operatorScreenshotStore struct {
	c     client.Client
	store artifactstore.Store
}

func (o operatorScreenshotStore) PutInteractionScreenshot(ctx context.Context, ns, session, requestRef string, png []byte) error {
	return artifacts.StoreInteractionScreenshot(ctx, o.c, o.store, ns, session, requestRef, png)
}

// TestExecuteToolContained_NoScreenshot_WhenCaptureErrors_PublishStillHappens
// is requirement (ii): a capture error leaves Screenshot nil, the ask still
// publishes (an approval must never be blocked by a screenshot failure), and
// the failure is logged.
func TestExecuteToolContained_NoScreenshot_WhenCaptureErrors_PublishStillHappens(t *testing.T) {
	logs := &guardedBuf{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	cap := &fakeCapturer{err: errors.New("cdp: target closed")}
	ft := &fakeBrowserDispatchTool{
		fakeDispatchTool: fakeDispatchTool{name: "browser_click", kind: tool.KindMCP, result: tool.Result{Content: "ok"}},
		capturer:         cap,
	}
	var published channelevents.Envelope
	l := screenshotDispatchLoop(t, []tool.Tool{ft}, &published)
	sess := &tool.SessionContext{Namespace: "ns", Name: "s"}

	_, _ = l.executeToolContained(context.Background(), sess, ft, "browser_click", json.RawMessage(`{}`), "tu-1", "", containParams{})

	assert.Equal(t, 1, cap.callCount(), "the capturer must still be invoked (and fail)")
	payload := decodeInteractionRequest(t, published)
	assert.Empty(t, payload.ScreenshotURL, "a capture failure must never attach a screenshot link")
	assert.Contains(t, logs.String(), "browser screenshot: capture failed", "a capture failure must be logged with context")
	assert.Contains(t, logs.String(), "cdp: target closed")
}

// TestExecuteToolContained_NeverCaptures_ForNonScreenshotProviderTool is
// requirement (iii): a plain tool.Tool (no browser.ScreenshotProvider) never
// gets host.captureScreenshot set, so the SAME ask-publishing hook that
// attaches a screenshot for a browser tool attaches nothing here.
func TestExecuteToolContained_NeverCaptures_ForNonScreenshotProviderTool(t *testing.T) {
	ft := &fakeDispatchTool{name: "read_file", kind: tool.KindMCP, result: tool.Result{Content: "ok"}}
	var published channelevents.Envelope
	l := screenshotDispatchLoop(t, []tool.Tool{ft}, &published)
	sess := &tool.SessionContext{Namespace: "ns", Name: "s"}

	_, _ = l.executeToolContained(context.Background(), sess, ft, "read_file", json.RawMessage(`{}`), "tu-1", "", containParams{})

	payload := decodeInteractionRequest(t, published)
	assert.Empty(t, payload.ScreenshotURL, "a non-browser tool must never attach a screenshot link")
}

// guardedBuf is a mutex-guarded io.Writer for slog output, mirroring
// failClosedLog (loop_precondition_failclosed_test.go): slog.SetDefault makes
// the handler reachable from any goroutine still running in the package's
// suite, so a bare bytes.Buffer would race under -race.
type guardedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (g *guardedBuf) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.Write(p)
}

func (g *guardedBuf) String() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.String()
}
