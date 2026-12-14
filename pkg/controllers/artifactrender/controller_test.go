package artifactrender_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
	oapfmt "github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/test/oaptest"

	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/html"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/oap"
)

func TestReconcile_ReadyOnHappyPath(t *testing.T) {
	scheme := testfixtures.NewScheme(t)
	cr := &spiceboxv1alpha1.ArtifactRender{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "ar-test-1",
			Namespace:  "default",
			Finalizers: []string{spiceboxv1alpha1.FinalizerArtifactRender},
		},
		Spec: spiceboxv1alpha1.ArtifactRenderSpec{
			Kind:           "html",
			Payload:        []byte("<h1>hi</h1>"),
			TimeoutSeconds: 30,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).WithStatusSubresource(cr).Build()
	r := &artifactrender.Reconciler{Client: c, Store: blobstore.NewMem(), MaxOutputAbsolute: 10 << 20}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-test-1", Namespace: "default"}})
	require.NoError(t, err, "Reconcile")

	got := &spiceboxv1alpha1.ArtifactRender{}
	require.NoError(t,
		c.Get(context.Background(), types.NamespacedName{Name: "ar-test-1", Namespace: "default"}, got),
		"Get ArtifactRender")
	assert.Equal(t, spiceboxv1alpha1.ArtifactRenderPhaseReady, got.Status.Phase,
		"phase; status=%+v", got.Status)
	assert.Equal(t, "text/html", got.Status.OutputMIME, "OutputMIME")
	assert.NotEmpty(t, got.Status.OutputRef, "OutputRef should be set after render")
	cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionReady)
	require.NotNil(t, cond, "Ready condition should be set")
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "Ready status")
}

// The operator renders the workshop draft's kind like any other: a valid
// bundle reaches Ready carrying the bundle MIME and the forced extension, so
// respond_to_user's attach and the download route have a Ready render to
// serve.
func TestReconcile_OapKind_ReadyWithBundleMIME(t *testing.T) {
	b, err := oapfmt.FromFolder(oaptest.WriteBundle(t))
	require.NoError(t, err)
	raw, err := oapfmt.Pack(b)
	require.NoError(t, err)

	scheme := testfixtures.NewScheme(t)
	cr := &spiceboxv1alpha1.ArtifactRender{
		ObjectMeta: metav1.ObjectMeta{Name: "ar-draft-1", Namespace: "default", Finalizers: []string{spiceboxv1alpha1.FinalizerArtifactRender}},
		Spec:       spiceboxv1alpha1.ArtifactRenderSpec{Kind: "oap", Filename: "demo-agent", Payload: raw, TimeoutSeconds: 30},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).WithStatusSubresource(cr).Build()
	r := &artifactrender.Reconciler{Client: c, Store: blobstore.NewMem(), MaxOutputAbsolute: 10 << 20}
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-draft-1", Namespace: "default"}})
	require.NoError(t, err)

	got := &spiceboxv1alpha1.ArtifactRender{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "ar-draft-1", Namespace: "default"}, got))
	assert.Equal(t, spiceboxv1alpha1.ArtifactRenderPhaseReady, got.Status.Phase, "status=%+v", got.Status)
	assert.Equal(t, oapfmt.ArtifactType, got.Status.OutputMIME)
	assert.Equal(t, "demo-agent"+oapfmt.DefaultExtension, got.Status.OutputFilename)
	assert.Equal(t, int64(len(raw)), got.Status.OutputSize)
}

// TestReconcile_FailureReasons covers the failure paths where Reconcile
// stamps a terminal Failed phase with a specific FailureReason. Each case
// builds a fake client with one ArtifactRender, reconciles, and asserts
// the phase + FailureReason.
func TestReconcile_FailureReasons(t *testing.T) {
	cases := []struct {
		name            string
		kind            string
		payload         []byte
		wantPhase       spiceboxv1alpha1.ArtifactRenderPhase
		wantReason      string
		wantMsgContains string
	}{
		{
			name:       "unregistered renderer kind → Failed/RendererUnknown",
			kind:       "no-such-renderer",
			payload:    []byte("anything"),
			wantPhase:  spiceboxv1alpha1.ArtifactRenderPhaseFailed,
			wantReason: spiceboxv1alpha1.ReasonArtifactRenderRendererUnknown,
		},
		{
			name:       "payload larger than MaxOutputAbsolute → Failed/PayloadTooLarge",
			kind:       "html",
			payload:    bigBytes(2 << 20),
			wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadTooLarge,
		},
		{
			name:            "truncated mid-tag html payload → Failed/MalformedInput",
			kind:            "html",
			payload:         []byte(`<!DOCTYPE html><html><body><img src="data:image/png;base64,iVBORw0K`),
			wantPhase:       spiceboxv1alpha1.ArtifactRenderPhaseFailed,
			wantReason:      spiceboxv1alpha1.ReasonArtifactRenderMalformedInput,
			wantMsgContains: "cut off",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := testfixtures.NewScheme(t)
			cr := &spiceboxv1alpha1.ArtifactRender{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "ar-fail",
					Namespace:  "default",
					Finalizers: []string{spiceboxv1alpha1.FinalizerArtifactRender},
				},
				Spec: spiceboxv1alpha1.ArtifactRenderSpec{
					Kind:           tc.kind,
					Payload:        tc.payload,
					TimeoutSeconds: 30,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).WithStatusSubresource(cr).Build()
			r := &artifactrender.Reconciler{Client: c, Store: blobstore.NewMem(), MaxOutputAbsolute: 10 << 20}
			_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-fail", Namespace: "default"}})

			got := &spiceboxv1alpha1.ArtifactRender{}
			require.NoError(t,
				c.Get(context.Background(), types.NamespacedName{Name: "ar-fail", Namespace: "default"}, got),
				"Get ArtifactRender")
			if tc.wantPhase != "" {
				assert.Equal(t, tc.wantPhase, got.Status.Phase, "phase")
			}
			assert.Equal(t, tc.wantReason, got.Status.FailureReason, "FailureReason")
			if tc.wantMsgContains != "" {
				assert.Contains(t, got.Status.FailureMessage, tc.wantMsgContains, "FailureMessage")
			}
		})
	}
}

func TestReconcile_FinalizerDropsArtifactstoreBytes(t *testing.T) {
	scheme := testfixtures.NewScheme(t)
	store := blobstore.NewMem()
	now := metav1.Now()
	seededRef := seedStore(store, "rendered bytes")
	cr := &spiceboxv1alpha1.ArtifactRender{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "ar-test-4",
			Namespace:         "default",
			Finalizers:        []string{spiceboxv1alpha1.FinalizerArtifactRender},
			DeletionTimestamp: &now,
		},
		Spec: spiceboxv1alpha1.ArtifactRenderSpec{
			Kind:    "html",
			Payload: []byte("<h1>hi</h1>"),
		},
		Status: spiceboxv1alpha1.ArtifactRenderStatus{
			Phase:     spiceboxv1alpha1.ArtifactRenderPhaseReady,
			OutputRef: string(seededRef),
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).WithStatusSubresource(cr).Build()
	r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-test-4", Namespace: "default"}})
	require.NoError(t, err, "Reconcile finalize")

	exists, _ := store.Exists(context.Background(), seededRef)
	assert.False(t, exists, "artifactstore bytes should be deleted by finalizer")
	_ = artifactstore.Ref("") // keep import
}

func bigBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'x'
	}
	return b
}

func seedStore(s *blobstore.Store, content string) artifactstore.Ref {
	ref, _ := s.Put(context.Background(), "test", strings.NewReader(content))
	return ref
}

// ownedRender is a render owned by AgentSession ns/owner reading payloadRef,
// in the shape the workshop draft route — the one legitimate payloadRef
// writer — creates.
func ownedRender(name, ns, owner, payloadRef string) *spiceboxv1alpha1.ArtifactRender {
	cr := &spiceboxv1alpha1.ArtifactRender{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Finalizers: []string{spiceboxv1alpha1.FinalizerArtifactRender},
		},
		Spec: spiceboxv1alpha1.ArtifactRenderSpec{Kind: "html", PayloadRef: payloadRef, TimeoutSeconds: 30},
	}
	if owner != "" {
		cr.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: spiceboxv1alpha1.SchemeBuilder.GroupVersion.String(),
			Kind:       "AgentSession", Name: owner, UID: "uid-" + types.UID(owner),
		}}
	}
	return cr
}

// The operator reads spec.payloadRef with its own unrestricted store, and a
// session runner can create an ArtifactRender with any spec. Unscoped, a
// runner could name another session's artifact (in any namespace), have it
// rendered into an output its own token may fetch, and have it deleted on
// finalize. The controller must refuse to read anything outside the owning
// session's key prefix, whatever admission let through.
func TestReconcile_PayloadRefScope(t *testing.T) {
	cases := []struct {
		name       string
		owner      string
		key        string
		wantPhase  spiceboxv1alpha1.ArtifactRenderPhase
		wantReason string
	}{
		{
			name: "owning session's own artifact: Ready", owner: "sess",
			key: "ns1/sess/workshop-draft-render/a.html", wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseReady,
		},
		{
			name: "sibling session's artifact: Failed/PayloadRefOutOfScope", owner: "sess",
			key: "ns1/victim/workshop-draft/secret.html", wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed,
			wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name: "another namespace's artifact: Failed/PayloadRefOutOfScope", owner: "sess",
			key: "ns2/sess/out/secret.html", wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed,
			wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name: "no AgentSession owner to scope to: Failed/PayloadRefOutOfScope", owner: "",
			key: "ns1/sess/out/a.html", wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed,
			wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := blobstore.NewMem()
			ref, err := store.Put(ctx, tc.key, strings.NewReader("<h1>secret</h1>"))
			require.NoError(t, err)

			cr := ownedRender("ar-scope", "ns1", tc.owner, string(ref))
			c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build()
			r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-scope", Namespace: "ns1"}})
			require.NoError(t, err)

			got := &spiceboxv1alpha1.ArtifactRender{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "ar-scope", Namespace: "ns1"}, got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "phase; status=%+v", got.Status)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason, "FailureReason")
			if tc.wantReason != "" {
				assert.Empty(t, got.Status.OutputRef, "a refused payload must never be materialized as output")
			}
		})
	}
}

// Finalize deletes spec.payloadRef. An out-of-scope ref must survive — it is
// another session's artifact — and the finalizer must still come off so the
// render does not wedge in Terminating. An in-scope ref is deleted as before.
func TestReconcile_FinalizeOnlyDeletesInScopePayloadRef(t *testing.T) {
	cases := []struct {
		name        string
		key         string
		wantDeleted bool
	}{
		{name: "owning session's payload: deleted", key: "ns1/sess/workshop-draft-render/a.oap", wantDeleted: true},
		{name: "sibling session's artifact: left in place", key: "ns1/victim/workshop-draft/b.oap", wantDeleted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := blobstore.NewMem()
			ref, err := store.Put(ctx, tc.key, strings.NewReader("bytes"))
			require.NoError(t, err)

			now := metav1.Now()
			cr := ownedRender("ar-fin", "ns1", "sess", string(ref))
			cr.DeletionTimestamp = &now
			c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build()
			r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-fin", Namespace: "ns1"}})
			require.NoError(t, err, "finalize must not error (and wedge) on an out-of-scope ref")

			exists, err := store.Exists(ctx, ref)
			require.NoError(t, err)
			assert.Equal(t, !tc.wantDeleted, exists, "payload bytes present after finalize")

			// The fake client removes an object once its last finalizer is
			// dropped while a deletion timestamp is set.
			err = c.Get(ctx, types.NamespacedName{Name: "ar-fin", Namespace: "ns1"}, &spiceboxv1alpha1.ArtifactRender{})
			assert.True(t, apierrors.IsNotFound(err), "finalizer must be removed so the render is deleted; got %v", err)
		})
	}
}
