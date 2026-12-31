package meta_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/pkg/agent/preview/markup"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
)

// webhookDownThenReady refuses the first create the way the API server does
// while the operator that serves the failurePolicy: Fail artifactrender webhook
// is being replaced, then admits and renders. creates counts the attempts.
func webhookDownThenReady(uid types.UID, creates *atomic.Int32) interceptor.Funcs {
	ready := readyOnCreate(uid)
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if creates.Add(1) == 1 {
				return apierrors.NewInternalError(errors.New(`failed calling webhook "artifactrender.agentprimitives.authzed.com": no endpoints available for service "spicebox-webhook"`))
			}
			return ready.Create(ctx, c, obj, opts...)
		},
	}
}

func TestArtifactPrepare_WaitsOutAnOperatorRestart(t *testing.T) {
	var creates atomic.Int32
	c := fake.NewClientBuilder().WithScheme(newPrepareArtifactScheme(t)).
		WithInterceptorFuncs(webhookDownThenReady("uid-1", &creates)).Build()
	tl := meta.NewArtifactPrepare(meta.ArtifactPrepareConfig{
		Client: c, Artifacts: newPrepareSvc(), AvailableKinds: []string{"html"},
		MaxInputBytes: 1 << 20, PollInterval: time.Millisecond,
	})
	args, err := json.Marshal(map[string]any{"kind": "html", "payload": "<h1>hi</h1>", "name": "report"})
	require.NoError(t, err)
	res, err := tl.Execute(memory.WithSystemApproval(context.Background(), "test"), args, &tool.SessionContext{Namespace: "default", Name: "sess1"})
	require.NoError(t, err)
	assert.False(t, res.IsError, "an operator restart must not fail the render; got: %s", res.Content)
	assert.Equal(t, int32(2), creates.Load(), "the refused create must be retried once the webhook is back")
}

func TestArtifactOfferView_PreviewWaitsOutAnOperatorRestart(t *testing.T) {
	var creates atomic.Int32
	svc := artifacts.NewService(memory.NewLocal(inmem.NewBackend()), nil)
	scope := memory.Scope{Kind: "session", ID: "default/sess1"}
	head := svc.NewArtifactID()
	sourceRevID := finalizeSourceCR(t, svc, scope, head, "css", "ar-src", types.UID("u-src"))
	tl := meta.NewArtifactOfferView(meta.ArtifactOfferViewConfig{
		Artifacts: svc, AvailableKinds: []string{"css"},
		NATSPublish: func(context.Context, string, []byte) error { return nil },
		Client: fake.NewClientBuilder().WithScheme(newOfferViewScheme(t)).
			WithInterceptorFuncs(webhookDownThenReady("uid-preview", &creates)).Build(),
		PollInterval: time.Millisecond,
		RenderFetch: func(context.Context, string, string, string) ([]byte, string, error) {
			return []byte(".panel{color:red}"), "text/css", nil
		},
		MarkupGen: markup.Fake{}.Generate,
	})
	ctx := memory.WithSystemApproval(context.Background(), "test")
	args, err := json.Marshal(map[string]any{"artifact_id": head})
	require.NoError(t, err)
	res, err := tl.Execute(ctx, args, &tool.SessionContext{Namespace: "default", Name: "sess1"})
	require.NoError(t, err)
	require.False(t, res.IsError, "got: %s", res.Content)

	// The preview is generated in the background, after one backoff step.
	assert.Eventually(t, func() bool {
		_, ok, err := svc.GetPreviewChild(ctx, scope, sourceRevID)
		return err == nil && ok
	}, 15*time.Second, 10*time.Millisecond, "the preview must be generated once the webhook is back")
}
