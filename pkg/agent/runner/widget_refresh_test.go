package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// A refresh button's page must reach everyone viewing the session, and must not
// be a way for a viewer to add widgets or touch another server's.
func TestHandleAppToolCall_PageReturnedByARefresh(t *testing.T) {
	const origin = "sidecartoolbox/dash-box"
	replace := json.RawMessage(`{"agentprimitives.authzed.com/replace":true}`)
	page := func(mod func(*tool.UIResourceSpec)) *tool.UIResourceSpec {
		w := &tool.UIResourceSpec{URI: "ui://dash/main", Origin: origin, HTML: []byte("<p>fresh</p>"), Meta: replace}
		if mod != nil {
			mod(w)
		}
		return w
	}
	cases := []struct {
		name        string
		page        *tool.UIResourceSpec
		isError     bool
		fromBinding bool // an agent-UI call: no widget made it
		limited     bool
		saved       bool
	}{
		{name: "the shown widget's newer page: takes its place for everyone", page: page(nil), saved: true},
		{name: "a page that did not ask to replace: not saved", page: page(func(w *tool.UIResourceSpec) { w.Meta = nil })},
		{name: "a page for a widget not shown: not added", page: page(func(w *tool.UIResourceSpec) { w.URI = "ui://dash/other" })},
		{name: "a page from another origin: not saved", page: page(func(w *tool.UIResourceSpec) { w.Origin = "mcpserver/dash-box" })},
		{name: "a failed call: not saved", page: page(nil), isError: true},
		{name: "not called from a widget: not saved", page: page(nil), fromBinding: true},
		{name: "over the per-minute limit: not saved", page: page(nil), limited: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			sess := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "disp", UID: "uid-1"}}
			sess.Status.ActiveWidgets = []spiceboxv1alpha1.WidgetRef{
				{ArtifactID: "old", Origin: origin, Key: widgetKey(ctx, page(nil))},
				{ArtifactID: "chart", Origin: origin},
			}
			c := fake.NewClientBuilder().WithScheme(uiResourceTestScheme(t)).WithObjects(sess).
				WithStatusSubresource(sess).WithInterceptorFuncs(readyOnCreateInterceptor()).Build()

			ft := &fakeAppTool{
				name: "dash_refresh", origin: origin, roHint: true, perm: authz.Permission{StateImpact: authz.Readonly},
				result: tool.Result{Content: "done", IsError: tc.isError, UIResource: tc.page},
			}
			l := newAppLoop(t, pipeline.NewRegistry(), map[string]tool.Tool{ft.name: ft})
			l.Client, l.Artifacts, l.AgentSession = c, uiResourceTestArtifactsService(), sess
			l.Status = NewStatusPatcher(c, k8sclient.ObjectKeyFromObject(sess))
			var mu sync.Mutex
			var kinds []channelevents.Kind
			l.EchoPublish = func(_ string, data []byte) error {
				var env channelevents.Envelope
				if err := json.Unmarshal(data, &env); err != nil {
					return err
				}
				mu.Lock()
				defer mu.Unlock()
				kinds = append(kinds, env.Kind)
				return nil
			}
			if tc.limited {
				l.AppToolRateLimiter = NewAppToolRateLimiter(map[string]int32{origin: 1}, time.Now)
				require.True(t, l.AppToolRateLimiter.Allow(origin))
			}
			caller := origin
			if tc.fromBinding {
				caller = ""
			}
			resp := l.HandleAppToolCall(ctx, &fakeInteract{allow: true}, "default", "disp",
				widgetCallEnvelope(t, ft.name, "user:viewer", caller, json.RawMessage(`{}`)))
			assert.NotContains(t, string(resp.Result), "fresh", "the page itself is not in the caller's answer")

			// The save runs in the background and ends by marking its key idle.
			require.Eventually(t, func() bool {
				busy := false
				l.widgetSaves.mu.Lock()
				defer l.widgetSaves.mu.Unlock()
				for _, st := range l.widgetSaves.keys {
					busy = busy || st.running
				}
				return !busy
			}, 10*time.Second, 5*time.Millisecond)

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, k8sclient.ObjectKeyFromObject(sess), &got))
			require.Len(t, got.Status.ActiveWidgets, 2, "a click never changes how many widgets there are")
			assert.Equal(t, "chart", got.Status.ActiveWidgets[1].ArtifactID)
			var renders spiceboxv1alpha1.ArtifactRenderList
			require.NoError(t, c.List(ctx, &renders))
			mu.Lock()
			defer mu.Unlock()
			if tc.saved {
				assert.NotEqual(t, "old", got.Status.ActiveWidgets[0].ArtifactID)
				assert.Equal(t, origin, got.Status.ActiveWidgets[0].Origin, "the new page's own button must keep working")
				assert.Len(t, renders.Items, 1)
				assert.Equal(t, []channelevents.Kind{channelevents.KindWidgetOffer}, kinds, "open pages are told; the channel is not messaged")
			} else {
				assert.Equal(t, "old", got.Status.ActiveWidgets[0].ArtifactID)
				assert.Empty(t, renders.Items)
				assert.Empty(t, kinds)
			}
		})
	}
}

// regionTool is a refresh tool whose page depends on its arguments. takes holds
// how long it needs for each.
type regionTool struct {
	*fakeAppTool
	takes map[string]time.Duration
}

func regionPage(region string) *tool.UIResourceSpec {
	return &tool.UIResourceSpec{
		URI: "ui://dash/main", Origin: "sidecartoolbox/dash-box", HTML: []byte(region),
		Meta: json.RawMessage(`{"agentprimitives.authzed.com/replace":true}`),
	}
}

func (r regionTool) Execute(_ context.Context, raw json.RawMessage, _ *tool.SessionContext) (tool.Result, error) {
	var in struct {
		Args struct {
			Region string `json:"region"`
		} `json:"args"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return tool.Result{}, err
	}
	time.Sleep(r.takes[in.Args.Region])
	return tool.Result{Content: "done", UIResource: regionPage(in.Args.Region)}, nil
}

// savedPage is one ArtifactRender the runner created, and when.
type savedPage struct {
	at   time.Duration
	page string
}

// refreshSession is a session showing one dashboard, inside a synctest bubble.
type refreshSession struct {
	t     *testing.T
	l     *Loop
	c     k8sclient.Client
	ctx   context.Context
	start time.Time
	mu    sync.Mutex
	saved []savedPage
	// pages maps each saved render's artifact ID to its page, and failStatus
	// names pages whose status write fails.
	pages      map[string]string
	failStatus map[string]bool
}

// newRefreshSession builds one. takes and renders are how long each page needs to
// be returned and to be rendered.
func newRefreshSession(ctx context.Context, t *testing.T, takes, renders map[string]time.Duration) *refreshSession {
	t.Helper()
	s := &refreshSession{t: t, start: time.Now(), ctx: memory.WithSystemApproval(ctx, "test"), pages: map[string]string{}}
	sess := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "disp", UID: "uid-1"}}
	sess.Status.ActiveWidgets = []spiceboxv1alpha1.WidgetRef{
		{ArtifactID: "old", Origin: "sidecartoolbox/dash-box", Key: widgetKey(s.ctx, regionPage(""))},
	}
	ready := readyOnCreateInterceptor()
	s.c = fake.NewClientBuilder().WithScheme(uiResourceTestScheme(t)).WithObjects(sess).WithStatusSubresource(sess).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, opts ...k8sclient.CreateOption) error {
				if ar, ok := obj.(*spiceboxv1alpha1.ArtifactRender); ok {
					s.mu.Lock()
					s.saved = append(s.saved, savedPage{at: time.Since(s.start), page: string(ar.Spec.Payload)})
					s.pages[ar.Labels[artifacts.LabelArtifactID]] = string(ar.Spec.Payload)
					s.mu.Unlock()
					time.Sleep(renders[string(ar.Spec.Payload)])
				}
				return ready.Create(ctx, c, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c k8sclient.Client, sub string, obj k8sclient.Object, patch k8sclient.Patch, opts ...k8sclient.SubResourcePatchOption) error {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				s.mu.Lock()
				for id, page := range s.pages {
					if s.failStatus[page] && strings.Contains(string(data), id) {
						s.mu.Unlock()
						return fmt.Errorf("status write for %q refused by the test", page)
					}
				}
				s.mu.Unlock()
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	rt := regionTool{takes: takes, fakeAppTool: &fakeAppTool{
		name: "dash_refresh", origin: "sidecartoolbox/dash-box", roHint: true, perm: authz.Permission{StateImpact: authz.Readonly},
	}}
	s.l = newAppLoop(t, pipeline.NewRegistry(), map[string]tool.Tool{rt.name: rt})
	s.l.Client, s.l.Artifacts, s.l.AgentSession = s.c, uiResourceTestArtifactsService(), sess
	s.l.Status = NewStatusPatcher(s.c, k8sclient.ObjectKeyFromObject(sess))
	return s
}

func (s *refreshSession) click(region string) {
	resp := s.l.HandleAppToolCall(s.ctx, &fakeInteract{allow: true}, "default", "disp",
		widgetCallEnvelope(s.t, "dash_refresh", "user:viewer", "sidecartoolbox/dash-box", json.RawMessage(`{"region":"`+region+`"}`)))
	assert.Equal(s.t, channelevents.AppToolCallStatusOK, resp.Status, "a click is never refused")
}

// agentShows is the agent's own tool call returning the dashboard.
func (s *refreshSession) agentShows(region string) {
	escalated := true
	applyUIResource(s.ctx, s.l.uiDeps(), nil, nil, "default", "disp", "uid-1", &escalated, tool.Result{UIResource: regionPage(region)})
}

// shown returns the page the session's dashboard now points at.
func (s *refreshSession) shown() string {
	s.t.Helper()
	var sess spiceboxv1alpha1.AgentSession
	require.NoError(s.t, s.c.Get(context.Background(), k8sclient.ObjectKey{Namespace: "default", Name: "disp"}, &sess))
	require.Len(s.t, sess.Status.ActiveWidgets, 1)
	var renders spiceboxv1alpha1.ArtifactRenderList
	require.NoError(s.t, s.c.List(context.Background(), &renders))
	for _, r := range renders.Items {
		if r.Labels[artifacts.LabelArtifactID] == sess.Status.ActiveWidgets[0].ArtifactID {
			return string(r.Spec.Payload)
		}
	}
	return sess.Status.ActiveWidgets[0].ArtifactID
}

// Every viewer sees the page that gets saved, so the last one asked for must be,
// and no amount of clicking may save pages faster than the interval.
func TestWidgetRefresh_WhichPagesAreSaved(t *testing.T) {
	const sec = time.Second
	type step struct {
		at     time.Duration
		region string
		agent  bool // the agent shows the page, instead of a viewer asking for it
	}
	var everySecond []step
	for i := range 12 {
		everySecond = append(everySecond, step{at: time.Duration(i) * sec, region: fmt.Sprint("p", i)})
	}
	cases := []struct {
		name       string
		steps      []step
		takes      map[string]time.Duration
		renders    map[string]time.Duration
		failStatus map[string]bool
		saved      []savedPage
		shown      string
	}{
		{name: "one click: saved at once",
			steps: []step{{region: "us"}},
			saved: []savedPage{{0, "us"}}, shown: "us"},
		{name: "a click while an earlier page is being saved: saved after it",
			steps: []step{{region: "us"}, {at: sec, region: "eu"}}, renders: map[string]time.Duration{"us": 10 * sec},
			saved: []savedPage{{0, "us"}, {15 * sec, "eu"}}, shown: "eu"},
		{name: "a click every second: one save per interval, ending with the last page",
			steps: everySecond,
			saved: []savedPage{{0, "p0"}, {5 * sec, "p4"}, {10 * sec, "p9"}, {15 * sec, "p11"}}, shown: "p11"},
		{name: "a click after a quiet period: saved at once",
			steps: []step{{region: "us"}, {at: 30 * sec, region: "eu"}},
			saved: []savedPage{{0, "us"}, {30 * sec, "eu"}}, shown: "eu"},
		{name: "an earlier click answered later: does not undo the later one",
			steps: []step{{region: "us"}, {at: sec, region: "eu"}},
			takes: map[string]time.Duration{"us": 3 * sec, "eu": sec},
			saved: []savedPage{{2 * sec, "eu"}}, shown: "eu"},
		{name: "the agent shows a page while a click waits: the click does not undo it",
			steps: []step{{region: "us"}, {at: sec, region: "eu"}, {at: 2 * sec, region: "jp", agent: true}},
			saved: []savedPage{{0, "us"}, {2 * sec, "jp"}}, shown: "jp"},
		{name: "the agent shows a page while a click is being saved: the click does not undo it",
			steps: []step{{region: "us"}, {at: sec, region: "jp", agent: true}}, renders: map[string]time.Duration{"us": 10 * sec},
			saved: []savedPage{{0, "us"}, {sec, "jp"}}, shown: "jp"},
		{name: "a later click whose save fails: an earlier click answered after it is still saved",
			steps: []step{{region: "us"}, {at: sec, region: "eu"}},
			takes: map[string]time.Duration{"us": 3 * sec, "eu": sec}, failStatus: map[string]bool{"eu": true},
			saved: []savedPage{{2 * sec, "eu"}, {7 * sec, "us"}}, shown: "us"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRefreshSession(t.Context(), t, tc.takes, tc.renders)
				s.failStatus = tc.failStatus
				for _, st := range tc.steps {
					go func() {
						// A millisecond late, so a click never ties with a save.
						if st.at > 0 {
							time.Sleep(st.at + time.Millisecond)
						}
						if st.agent {
							s.agentShows(st.region)
						} else {
							s.click(st.region)
						}
					}()
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				for i := range s.saved {
					s.saved[i].at = s.saved[i].at.Round(sec)
				}
				assert.Equal(t, tc.saved, s.saved)
				assert.Equal(t, tc.shown, s.shown())
			})
		})
	}
}

// A page still waiting when the runner stops is lost, so it must be logged, and
// nothing may outlive the session. synctest fails a test that leaves a
// goroutine behind.
func TestWidgetRefresh_RunnerStopsWithAPageWaiting(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(s *refreshSession, cancel context.CancelFunc)
	}{
		{name: "stopped by a signal: the context ends first", stop: func(s *refreshSession, cancel context.CancelFunc) {
			cancel()
			synctest.Wait()
			s.l.LogUnsavedWidgets(s.ctx)
		}},
		{name: "the run ended: the context is still live", stop: func(s *refreshSession, cancel context.CancelFunc) {
			s.l.LogUnsavedWidgets(s.ctx)
			cancel()
			synctest.Wait()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var unsaved int
				ctx, cancel := context.WithCancel(ctrllog.IntoContext(t.Context(), funcr.New(func(_, args string) {
					mu.Lock()
					defer mu.Unlock()
					if strings.Contains(args, "stopped before a refreshed widget was saved") {
						unsaved++
					}
				}, funcr.Options{})))
				defer cancel()
				s := newRefreshSession(ctx, t, nil, nil)
				s.click("us")
				synctest.Wait()
				s.click("eu")
				synctest.Wait()
				tc.stop(s, cancel)

				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, 1, unsaved, "the waiting page is logged once")
				assert.Equal(t, "us", s.shown())
				for _, st := range s.l.widgetSaves.keys {
					assert.False(t, st.running, "the saving goroutine ended")
				}
			})
		})
	}
}

// The loop and a refresh record widgets from different goroutines. Each reads
// the list and then writes it, so without the lock one overwrites the other.
func TestRecordingWidgets_LoopAndRefreshDoNotLoseEachOther(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	sess := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "disp"}}
	c := fake.NewClientBuilder().WithScheme(uiResourceTestScheme(t)).WithObjects(sess).
		WithStatusSubresource(sess).WithInterceptorFuncs(readyOnCreateInterceptor()).Build()
	l := &Loop{Client: c, Artifacts: uiResourceTestArtifactsService(), Status: NewStatusPatcher(c, k8sclient.ObjectKeyFromObject(sess))}

	var wg sync.WaitGroup
	for range maxActiveWidgets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			applyUIResource(ctx, l.uiDeps(), nil, nil, "default", "disp", "", nil,
				tool.Result{UIResource: &tool.UIResourceSpec{URI: "ui://x", HTML: []byte("<p/>")}})
		}()
	}
	wg.Wait()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(ctx, k8sclient.ObjectKeyFromObject(sess), &got))
	assert.Len(t, got.Status.ActiveWidgets, maxActiveWidgets)
}
