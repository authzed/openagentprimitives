package runner

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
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

			// The save runs in the background and ends by releasing its key.
			require.Eventually(t, func() bool {
				busy := false
				l.widgetRefreshes.Range(func(_, _ any) bool { busy = true; return false })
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
