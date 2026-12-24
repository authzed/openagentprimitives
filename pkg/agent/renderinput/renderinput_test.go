package renderinput_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/outage"
	"github.com/authzed/openagentprimitives/pkg/agent/renderinput"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
)

// uploads is an Uploader that issues "mem://issued/<render>".
type uploads struct {
	calls int
	got   []byte
}

func (u *uploads) UploadRenderInput(_ context.Context, ns, sess, render string, data []byte) (string, error) {
	u.calls++
	u.got = data
	return "mem://issued/" + ns + "/" + sess + "/" + render, nil
}

func newClient(t *testing.T) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s))
	return fake.NewClientBuilder().WithScheme(s).Build()
}

func newRender() *spiceboxv1alpha1.ArtifactRender {
	return artifacts.NewRender("ar-1", "ns1", "sess", "uid", "artifact-1", spiceboxv1alpha1.ArtifactRenderSpec{Kind: "html"}, nil)
}

func TestCreate_InlineOrUploaded(t *testing.T) {
	cases := []struct {
		name       string
		size       int
		noUploader bool
		wantUpload bool
	}{
		{name: "at the threshold: inline", size: renderinput.InlineMax},
		{name: "one byte over: uploaded, and the CR carries only the issued ref", size: renderinput.InlineMax + 1, wantUpload: true},
		{name: "over, but no uploader wired: inline", size: renderinput.InlineMax + 1, noUploader: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := newClient(t)
			up := &uploads{}
			var uploader renderinput.Uploader = up
			if tc.noUploader {
				uploader = nil
			}
			payload := bytes.Repeat([]byte("x"), tc.size)
			require.NoError(t, renderinput.Create(ctx, c, uploader, "sess", newRender(), payload))

			var got spiceboxv1alpha1.ArtifactRender
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "ns1", Name: "ar-1"}, &got))
			if tc.wantUpload {
				assert.Equal(t, "mem://issued/ns1/sess/ar-1", got.Spec.PayloadRef)
				assert.Empty(t, got.Spec.Payload)
				assert.Len(t, up.got, tc.size)
				return
			}
			assert.Zero(t, up.calls)
			assert.Empty(t, got.Spec.PayloadRef)
			assert.Len(t, got.Spec.Payload, tc.size)
		})
	}
}

// A refusal is final: the render is not created, and the operator's reason
// reaches the caller.
func TestCreate_UploadRefused_CreatesNothing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "render input is over the limit", http.StatusRequestEntityTooLarge)
	}))
	t.Cleanup(srv.Close)
	c := newClient(t)
	err := renderinput.Create(context.Background(), c, httpclient.New(srv.URL, "tok"), "sess", newRender(), make([]byte, renderinput.InlineMax+1))
	assert.ErrorContains(t, err, "render input is over the limit")
	assert.EqualValues(t, 1, calls.Load(), "a 4xx must not be retried")
	var list spiceboxv1alpha1.ArtifactRenderList
	require.NoError(t, c.List(context.Background(), &list))
	assert.Empty(t, list.Items)
}

// flaky fails its first n uploads the way an unreachable operator does.
type flaky struct {
	uploads
	n int
}

func (f *flaky) UploadRenderInput(ctx context.Context, ns, sess, render string, data []byte) (string, error) {
	if f.n > 0 {
		f.n--
		return "", assert.AnError
	}
	return f.uploads.UploadRenderInput(ctx, ns, sess, render, data)
}

// Not parallel: it shortens the package-level outage schedule.
func TestCreate_UploadWaitsOutAnOperatorRestart(t *testing.T) {
	prev := outage.Default
	outage.Default = outage.Schedule{Initial: time.Millisecond, Cap: 4 * time.Millisecond, Budget: 10 * time.Second}
	t.Cleanup(func() { outage.Default = prev })

	up := &flaky{n: 3}
	c := newClient(t)
	require.NoError(t, renderinput.Create(context.Background(), c, up, "sess", newRender(), make([]byte, renderinput.InlineMax+1)))
	assert.Equal(t, 1, up.calls)
}
