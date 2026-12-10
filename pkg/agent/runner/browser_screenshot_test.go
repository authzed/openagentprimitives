package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

// browserScreenshotTestScheme builds a scheme carrying the ArtifactRender CRD
// type. package runner (this file) cannot reuse another file's internal-test
// scheme helper across _test.go files of the same package that declare their
// own (see apptoolsGrantTestScheme's doc comment) — each file in this
// package's test suite mints its own, so this one does too.
func browserScreenshotTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s), "AddToScheme")
	return s
}

// fakeScreenshotPutter is a minimal screenshotArtifactPutter recorder: it
// never touches real storage, just remembers the keys/bytes it was asked to
// Put and hands back a fixed Ref.
type fakeScreenshotPutter struct {
	ref   artifactstore.Ref
	err   error
	calls []struct {
		key   string
		bytes []byte
	}
}

func (f *fakeScreenshotPutter) Put(_ context.Context, key string, r io.Reader) (artifactstore.Ref, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	f.calls = append(f.calls, struct {
		key   string
		bytes []byte
	}{key: key, bytes: b})
	if f.err != nil {
		return "", f.err
	}
	return f.ref, nil
}

// fixedNames makes the stored render's name and artifact id deterministic so a
// test can read the CR back.
func fixedNames(deps screenshotStoreDeps) screenshotStoreDeps {
	deps.NewRenderName = func(session string) string { return "ar-" + session + "-fixed" }
	deps.NewArtifactID = func() string { return "artifact-fixed" }
	return deps
}

func getRender(t *testing.T, c client.Client, ns string) spiceboxv1alpha1.ArtifactRender {
	t.Helper()
	var cr spiceboxv1alpha1.ArtifactRender
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "ar-s1-fixed"}, &cr))
	return cr
}

func TestStoreScreenshotArtifact_InlineVsRef(t *testing.T) {
	scheme := browserScreenshotTestScheme(t)
	sess := channelevents.SessionRef{Namespace: "default", Name: "s1"}
	const requestRef = "req-shot-1"

	t.Run("PNG under the 256 KiB cap is stored inline, marked as this request's screenshot", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		putter := &fakeScreenshotPutter{ref: "mem://should-not-be-used"}
		deps := fixedNames(screenshotStoreDeps{Client: c, ArtifactStore: putter, SessionUID: types.UID("sess-uid-1")})
		small := bytes.Repeat([]byte{0xAB}, 1024) // < 256 KiB

		require.NoError(t, storeScreenshotArtifact(context.Background(), deps, sess, requestRef, small))

		cr := getRender(t, c, sess.Namespace)
		assert.Equal(t, "image", cr.Spec.Kind)
		assert.Equal(t, small, []byte(cr.Spec.Payload), "small PNG must be inline")
		assert.Empty(t, cr.Spec.PayloadRef, "small PNG must not set PayloadRef")
		assert.True(t, artifacts.IsInteractionScreenshotFor(&cr, "s1", requestRef),
			"the render is found by its request and session, never by a name handed out")
		assert.False(t, artifacts.IsInteractionScreenshotFor(&cr, "s1", "req-other"), "and by no other request")
		assert.False(t, artifacts.IsInteractionScreenshotFor(&cr, "s2", requestRef), "and by no other session")
		assert.Empty(t, putter.calls, "artifactstore.Put must not be called for an inline-sized PNG")
	})

	t.Run("PNG over the 256 KiB cap is stored by ref", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		putter := &fakeScreenshotPutter{ref: "mem://default/s1/screenshot.png"}
		deps := fixedNames(screenshotStoreDeps{Client: c, ArtifactStore: putter, SessionUID: types.UID("sess-uid-1")})
		big := bytes.Repeat([]byte{0xCD}, 300*1024) // > 256 KiB

		require.NoError(t, storeScreenshotArtifact(context.Background(), deps, sess, requestRef, big))

		cr := getRender(t, c, sess.Namespace)
		assert.Nil(t, cr.Spec.Payload, "big PNG must not be inlined")
		assert.Equal(t, "mem://default/s1/screenshot.png", cr.Spec.PayloadRef, "big PNG must be stored by ref")
		require.Len(t, putter.calls, 1, "artifactstore.Put must be called exactly once for an oversized PNG")
		assert.Equal(t, big, putter.calls[0].bytes, "the exact PNG bytes must reach the artifact store")
	})

	t.Run("artifact store Put failure is returned, not swallowed", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		putErr := errors.New("boom: store unavailable")
		deps := screenshotStoreDeps{Client: c, ArtifactStore: &fakeScreenshotPutter{err: putErr}, SessionUID: types.UID("sess-uid-1")}
		big := bytes.Repeat([]byte{0xEF}, 300*1024)

		err := storeScreenshotArtifact(context.Background(), deps, sess, requestRef, big)
		require.Error(t, err)
		assert.ErrorIs(t, err, putErr)
	})

	t.Run("no session UID to own the render: nothing is stored", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		deps := screenshotStoreDeps{Client: c}
		require.Error(t, storeScreenshotArtifact(context.Background(), deps, sess, requestRef, bytes.Repeat([]byte{0x01}, 16)))
		var list spiceboxv1alpha1.ArtifactRenderList
		require.NoError(t, c.List(context.Background(), &list))
		assert.Empty(t, list.Items, "an unowned render would outlive its session")
	})

	t.Run("CR Create failure is returned, not swallowed", func(t *testing.T) {
		createErr := errors.New("boom: create refused")
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					return createErr
				},
			}).
			Build()
		deps := screenshotStoreDeps{Client: c, SessionUID: types.UID("sess-uid-1")}

		require.Error(t, storeScreenshotArtifact(context.Background(), deps, sess, requestRef, bytes.Repeat([]byte{0x01}, 16)))
	})
}
