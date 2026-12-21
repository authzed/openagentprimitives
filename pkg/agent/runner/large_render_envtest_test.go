//go:build integration

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/authzed/openagentprimitives/pkg/agent/outage"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/image"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/mcpui"
	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	webartifactrender "github.com/authzed/openagentprimitives/pkg/controllers/webhooks/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// largeRenderEnv is everything a runner's render passes through in production:
// a real API server (so its object size limit is real), the operator's upload
// and artifact routes, the real admission webhook, and the real render
// controller over one store.
type largeRenderEnv struct {
	client  k8sclient.Client // the runner's: creates pass the webhook as its ServiceAccount
	operURL string
	upload  *httpclient.Client
	store   artifactstore.Store
	sess    *spiceboxv1alpha1.AgentSession
	ctx     context.Context
}

const (
	largeRenderNS    = "large-render"
	largeRenderToken = "session-token"
)

func newLargeRenderEnv(t *testing.T) *largeRenderEnv {
	t.Helper()
	env := testenv.Shared(t)
	ctx, cancel := context.WithCancel(memory.WithSystemApproval(context.Background(), "test"))
	t.Cleanup(cancel)
	require.NoError(t, k8sclient.IgnoreAlreadyExists(env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: largeRenderNS}})))
	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: largeRenderNS},
		Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "demo-class", Prompt: spiceboxv1alpha1.PromptSource{Inline: "hi"}},
	}
	require.NoError(t, env.Client.Create(ctx, sess))

	store := blobstore.NewMem()
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: largeRenderNS, Name: "sess"}, largeRenderToken, "")
	srv := httptest.NewServer(httpsrv.NewHandler(memory.NewLocal(inmem.NewBackend()), reg, httpsrv.WithArtifact(env.Client, store)))
	t.Cleanup(srv.Close)

	// envtest registers no webhooks, so run the real one in front of creates.
	hook := webartifactrender.New(env.Client, store, admission.NewDecoder(env.Client.Scheme()))
	base, err := k8sclient.NewWithWatch(env.Cfg, k8sclient.Options{Scheme: env.Client.Scheme()})
	require.NoError(t, err)
	runnerClient := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, opts ...k8sclient.CreateOption) error {
			raw, err := json.Marshal(obj)
			if err != nil {
				return err
			}
			resp := hook.Handle(ctx, admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Create, Namespace: obj.GetNamespace(), Object: runtime.RawExtension{Raw: raw},
				UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:" + largeRenderNS + ":sess-runner-sa"},
			}})
			if !resp.Allowed {
				t.Errorf("admission denied the runner's own render: %s", resp.Result.Message)
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	r := &artifactrender.Reconciler{Client: env.Client, APIReader: env.Client, Store: store}
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			var list spiceboxv1alpha1.ArtifactRenderList
			if err := env.Client.List(ctx, &list, k8sclient.InNamespace(largeRenderNS)); err == nil {
				for i := range list.Items {
					if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: k8sclient.ObjectKeyFromObject(&list.Items[i])}); err != nil && ctx.Err() == nil {
						t.Logf("reconcile: %v", err)
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	return &largeRenderEnv{
		client: runnerClient, operURL: srv.URL, upload: httpclient.New(srv.URL, largeRenderToken),
		store: store, sess: sess, ctx: ctx,
	}
}

// output reads a render's bytes back through the operator's artifact route, as
// webd does.
func (e *largeRenderEnv) output(t *testing.T, render string) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.operURL+"/artifact/"+largeRenderNS+"/sess/"+render+"/output", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+largeRenderToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return b
}

// A widget page at the 5 MiB limit, over three times what an ArtifactRender can
// hold, must come back byte for byte from where the browser's copy is read, and
// its upload must go when the render does.
func TestLargeWidget_EndToEnd(t *testing.T) {
	e := newLargeRenderEnv(t)
	page := bytes.Repeat([]byte("<p>0123456789</p>"), int(channelassets.MaxWidgetBytes)/17+1)[:channelassets.MaxWidgetBytes]
	sw := &recordingWidgetStatusWriter{}
	escalated := false
	pub := newFakePublisher(t)
	deps := uiResourceDeps{Client: e.client, Artifacts: uiResourceTestArtifactsService(), Inputs: e.upload, Status: sw, PollInterval: 20 * time.Millisecond}
	out := applyUIResource(e.ctx, deps, pub.Publish, nil, largeRenderNS, "sess", e.sess.UID, &escalated,
		tool.Result{Content: "summary", UIResource: &tool.UIResourceSpec{URI: "ui://big", HTML: page}})
	require.True(t, sw.called, "the widget must be stored; the agent was told: %s", out.Content)
	assert.Equal(t, "summary", out.Content)

	var list spiceboxv1alpha1.ArtifactRenderList
	require.NoError(t, e.client.List(e.ctx, &list, k8sclient.InNamespace(largeRenderNS)))
	require.Len(t, list.Items, 1)
	cr := list.Items[0]
	assert.Empty(t, cr.Spec.Payload)
	ref := artifactstore.Ref(cr.Spec.PayloadRef)
	require.NoError(t, artifactstore.RequireRenderInput(e.store, largeRenderNS, "sess", cr.Name, ref))
	assert.True(t, bytes.Equal(page, e.output(t, cr.Name)), "the stored widget must be byte-identical")

	require.NoError(t, e.client.Delete(e.ctx, &cr))
	require.Eventually(t, func() bool {
		exists, err := e.store.Exists(e.ctx, ref)
		return err == nil && !exists
	}, 30*time.Second, 50*time.Millisecond, "deleting the render must delete its upload")
}

// bytesDownloader is a meta.FileDownloader that returns itself for any file.
type bytesDownloader []byte

func (b bytesDownloader) Download(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(b)), nil
}

// artifact_prepare advertises 8 MiB for an image. Sent inline, anything past
// roughly 1.1 MiB is refused by etcd, as a 500 that outage.Create takes for an
// operator restart: the tool used to wait out the whole two-minute budget and
// then fail. Uploaded, it works.
func TestLargeImage_ArtifactPrepare(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 640, 520))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range img.Pix {
		img.Pix[i] = byte(rng.Uint32())
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	require.Greater(t, buf.Len(), 1200<<10, "precondition: just past what an inline payload can hold")

	for _, tc := range []struct {
		name     string
		uploaded bool
	}{
		{name: "inline, as before: the API server refuses it"},
		{name: "uploaded: rendered", uploaded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLargeRenderEnv(t)
			cfg := meta.ArtifactPrepareConfig{
				Client: e.client, Artifacts: artifacts.NewService(memory.NewLocal(inmem.NewBackend()), nil),
				AvailableKinds: []string{"image"}, MaxInputBytes: 8 << 20, PollInterval: 20 * time.Millisecond,
				FileDownloader: bytesDownloader(buf.Bytes()),
			}
			if tc.uploaded {
				cfg.RenderInputs = e.upload
			} else {
				prev := outage.Default
				outage.Default = outage.Schedule{Initial: time.Millisecond, Cap: time.Millisecond, Budget: 5 * time.Millisecond}
				t.Cleanup(func() { outage.Default = prev })
			}
			args, err := json.Marshal(map[string]any{"kind": "image", "source": "container_file", "payload": "file_1", "filename": "chart.png", "alt_text": "noise"})
			require.NoError(t, err)
			res, err := meta.NewArtifactPrepare(cfg).Execute(e.ctx, args,
				&tool.SessionContext{Namespace: largeRenderNS, Name: "sess", AgentSessionUID: e.sess.UID})
			require.NoError(t, err)
			t.Logf("result: %s", res.Content)
			if !tc.uploaded {
				assert.True(t, res.IsError)
				assert.Contains(t, res.Content, "request is too large")
				return
			}
			require.False(t, res.IsError, res.Content)
			assert.Contains(t, res.Content, `"status":"ready"`)
		})
	}
}
