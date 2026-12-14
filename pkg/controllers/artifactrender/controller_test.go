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

// sessionOwner is an AgentSession ownerReference in this API group.
func sessionOwner(name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: spiceboxv1alpha1.SchemeBuilder.GroupVersion.String(),
		Kind:       "AgentSession", Name: name, UID: uid,
	}
}

// liveSession is an AgentSession the API server holds in ns1. Its UID is
// "uid-<name>", which is also what sessionOwner(name, "uid-"+name) carries.
func liveSession(name string) *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "ns1", UID: types.UID("uid-" + name),
	}}
}

// ownedRender is a render in ns1 reading payloadRef with the given owners, in
// the shape the workshop draft route — the one legitimate payloadRef writer —
// creates.
func ownedRender(name, payloadRef string, owners ...metav1.OwnerReference) *spiceboxv1alpha1.ArtifactRender {
	return &spiceboxv1alpha1.ArtifactRender{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns1", Generation: 1,
			Finalizers:      []string{spiceboxv1alpha1.FinalizerArtifactRender},
			OwnerReferences: owners,
		},
		Spec: spiceboxv1alpha1.ArtifactRenderSpec{Kind: "html", PayloadRef: payloadRef, TimeoutSeconds: 30},
	}
}

// The operator reads spec.payloadRef with its own unrestricted store, and a
// session runner can create an ArtifactRender with any spec and any
// ownerReferences. With the admission webhook absent, a runner could name a
// sibling session as owner (or add it as a second owner) and point payloadRef
// at that sibling's artifact. The controller must read only a ref under the
// prefix of a render's SOLE AgentSession owner, and only when that owner's UID
// is the live session's.
func TestReconcile_PayloadRefScope(t *testing.T) {
	own := sessionOwner("sess", "uid-sess")
	cases := []struct {
		name       string
		owners     []metav1.OwnerReference
		key        string
		wantPhase  spiceboxv1alpha1.ArtifactRenderPhase
		wantReason string
	}{
		{
			name:   "sole owner is the live session, its own artifact: Ready, PayloadRefInScope=True",
			owners: []metav1.OwnerReference{own}, key: "ns1/sess/workshop-draft-render/a.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseReady,
		},
		{
			name:   "sibling session's artifact: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{own}, key: "ns1/victim/workshop-draft/secret.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:   "another namespace's artifact: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{own}, key: "ns2/sess/out/secret.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:      "no AgentSession owner to scope to: Failed/PayloadRefOutOfScope",
			key:       "ns1/sess/out/a.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:   "two AgentSession owners, ref under the first: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{own, sessionOwner("victim", "uid-victim")}, key: "ns1/sess/out/a.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:   "same-namespace forged owner (sibling's name, not its UID), sibling's artifact: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{sessionOwner("victim", "uid-forged")}, key: "ns1/victim/workshop-draft/secret.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:   "owner names a session that does not exist: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{sessionOwner("gone", "uid-gone")}, key: "ns1/gone/out/a.html",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := blobstore.NewMem()
			ref, err := store.Put(ctx, tc.key, strings.NewReader("<h1>secret</h1>"))
			require.NoError(t, err)

			cr := ownedRender("ar-scope", string(ref), tc.owners...)
			c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).
				WithObjects(cr, liveSession("sess"), liveSession("victim")).WithStatusSubresource(cr).Build()
			r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-scope", Namespace: "ns1"}})
			require.NoError(t, err)

			got := &spiceboxv1alpha1.ArtifactRender{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "ar-scope", Namespace: "ns1"}, got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "phase; status=%+v", got.Status)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason, "FailureReason")
			scoped := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope)
			require.NotNil(t, scoped, "a payloadRef render must carry PayloadRefInScope")
			if tc.wantReason != "" {
				assert.Empty(t, got.Status.OutputRef, "a refused payload must never be materialized as output")
				assert.Equal(t, metav1.ConditionFalse, scoped.Status)
				assert.Equal(t, tc.wantReason, scoped.Reason)
			} else {
				assert.Equal(t, metav1.ConditionTrue, scoped.Status)
			}
		})
	}
}

// Finalize deletes spec.payloadRef. A ref the render cannot show it owns must
// survive — it may be another session's artifact — and the finalizer must
// still come off so the render does not wedge in Terminating.
//
// A render is normally finalized after its session is gone (the ownerReference
// cascade), so "owner not found" is the common case and is decided by the
// render's own PayloadRefInScope record: deleted only when the controller
// verified the owner's UID against the live session for this generation.
func TestReconcile_FinalizeOnlyDeletesInScopePayloadRef(t *testing.T) {
	verified := metav1.Condition{
		Type: spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefVerified, ObservedGeneration: 1,
		LastTransitionTime: metav1.Now(),
	}
	staleVerified := verified
	staleVerified.ObservedGeneration = 0

	cases := []struct {
		name        string
		owner       metav1.OwnerReference
		key         string
		sessionLive bool
		cond        *metav1.Condition
		wantDeleted bool
	}{
		{
			name: "live owner, its own payload: deleted", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/sess/workshop-draft-render/a.oap", sessionLive: true, wantDeleted: true,
		},
		{
			name: "live owner, sibling session's artifact: left in place", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/victim/workshop-draft/b.oap", sessionLive: true, wantDeleted: false,
		},
		{
			name:  "same-namespace forged owner (sibling's name, not its UID), sibling's artifact: left in place",
			owner: sessionOwner("victim", "uid-forged"), key: "ns1/victim/workshop-draft/b.oap",
			sessionLive: true, cond: &verified, wantDeleted: false,
		},
		{
			name: "owner gone, verified on this generation: deleted", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/sess/workshop-draft-render/a.oap", cond: &verified, wantDeleted: true,
		},
		{
			name: "owner gone, never verified: left in place", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/sess/workshop-draft-render/a.oap", wantDeleted: false,
		},
		{
			name: "owner gone, verified on an older generation: left in place", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/sess/workshop-draft-render/a.oap", cond: &staleVerified, wantDeleted: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := blobstore.NewMem()
			ref, err := store.Put(ctx, tc.key, strings.NewReader("bytes"))
			require.NoError(t, err)

			now := metav1.Now()
			cr := ownedRender("ar-fin", string(ref), tc.owner)
			cr.DeletionTimestamp = &now
			if tc.cond != nil {
				cr.Status.Conditions = []metav1.Condition{*tc.cond}
			}
			b := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithObjects(cr, liveSession("victim")).WithStatusSubresource(cr)
			if tc.sessionLive {
				b = b.WithObjects(liveSession("sess"))
			}
			c := b.Build()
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
