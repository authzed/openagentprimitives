package artifactrender_test

import (
	"bytes"
	"context"
	"image"
	pngenc "image/png"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
	oapfmt "github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/test/oaptest"

	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/html"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/image"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/mcpui"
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

// An interaction screenshot's render holds only a reference to its bytes; the
// finalizer — which runs when the render's owning AgentSession is deleted —
// removes both the stored screenshot and the rendered copy.
func TestReconcile_FinalizerDeletesAnInteractionScreenshotsStoredBytes(t *testing.T) {
	scheme := testfixtures.NewScheme(t)
	store := blobstore.NewMem()
	ctx := context.Background()
	payloadRef, err := store.Put(ctx, artifacts.InteractionScreenshotKey("default", "s", "id-1"), strings.NewReader("\x89PNG\r\n\x1a\nPIXELS"))
	require.NoError(t, err)
	outRef := seedStore(store, "rendered copy")
	now := metav1.Now()
	cr := artifacts.NewInteractionScreenshotRender("default", "s", "uid-s", "req-1", "artifact-1", string(payloadRef))
	cr.Finalizers = []string{spiceboxv1alpha1.FinalizerArtifactRender}
	cr.DeletionTimestamp = &now
	// As the render path leaves it: verified against the live session, which
	// the finalizer requires once the session is gone.
	cr.Status = spiceboxv1alpha1.ArtifactRenderStatus{
		Phase: spiceboxv1alpha1.ArtifactRenderPhaseReady, OutputRef: string(outRef),
		Conditions: []metav1.Condition{{
			Type: spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope, Status: metav1.ConditionTrue,
			Reason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefVerified, ObservedGeneration: cr.Generation,
		}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).WithStatusSubresource(cr).Build()
	r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cr.Name, Namespace: "default"}})
	require.NoError(t, err)

	for _, ref := range []artifactstore.Ref{payloadRef, outRef} {
		exists, err := store.Exists(ctx, ref)
		require.NoError(t, err)
		assert.False(t, exists, "%s must be deleted with the render", ref)
	}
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
			// Well past the owner-not-found grace unless a test says otherwise.
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)),
			Finalizers:        []string{spiceboxv1alpha1.FinalizerArtifactRender},
			OwnerReferences:   owners,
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
			name:   "the input its runner uploaded for this render: Ready, PayloadRefInScope=True",
			owners: []metav1.OwnerReference{own}, key: "_render-input/ns1/sess/ar-scope",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseReady,
		},
		{
			name:   "the input uploaded for another render of the same session: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{own}, key: "_render-input/ns1/sess/ar-other",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:   "a sibling's uploaded input: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{own}, key: "_render-input/ns1/victim/ar-scope",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope,
		},
		{
			name:   "its own session's artifact that is not a render input: Failed/PayloadRefOutOfScope",
			owners: []metav1.OwnerReference{own}, key: "ns1/sess/tc-uid/out/report.html",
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
// verified the owner's UID against the live session for this spec. The same
// record decides when a NEW session has since taken the owner's name.
//
// Every render here is at generation 2, one past its generation-1 spec: the
// API server bumps metadata.generation when it marks an object that has
// finalizers as deleting. The fake client does not, so the table sets it;
// TestFinalize_RealAPIServer_DeletesVerifiedPayloadRef proves the bump.
func TestReconcile_FinalizeOnlyDeletesInScopePayloadRef(t *testing.T) {
	verified := metav1.Condition{
		Type: spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonArtifactRenderPayloadRefVerified, ObservedGeneration: 1,
		LastTransitionTime: metav1.Now(),
	}
	// Two behind: the delete accounts for one, so the spec changed after the check.
	staleVerified := verified
	staleVerified.ObservedGeneration = 0
	refused := verified
	refused.Status, refused.Reason = metav1.ConditionFalse, spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope

	cases := []struct {
		name        string
		owner       metav1.OwnerReference
		key         string
		sessionLive bool
		cond        *metav1.Condition
		wantDeleted bool
	}{
		{
			name: "the input uploaded for this render, session gone, verified earlier: deleted", owner: sessionOwner("sess", "uid-sess"),
			key: "_render-input/ns1/sess/ar-fin", cond: &verified, wantDeleted: true,
		},
		{
			name: "the input uploaded for another render: kept", owner: sessionOwner("sess", "uid-sess"),
			key: "_render-input/ns1/sess/ar-other", sessionLive: true, wantDeleted: false,
		},
		{
			name: "its own session's artifact that is not a render input: kept", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/sess/tc-uid/stdout", sessionLive: true, wantDeleted: false,
		},
		{
			name: "live owner, its own payload: deleted", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/sess/workshop-draft-render/a.oap", sessionLive: true, wantDeleted: true,
		},
		{
			name: "live owner, sibling session's artifact: left in place", owner: sessionOwner("sess", "uid-sess"),
			key: "ns1/victim/workshop-draft/b.oap", sessionLive: true, wantDeleted: false,
		},
		{
			// A forged UID never matched a live session, so it was never verified.
			name:  "same-namespace forged owner (sibling's name, not its UID), sibling's artifact: left in place",
			owner: sessionOwner("victim", "uid-forged"), key: "ns1/victim/workshop-draft/b.oap",
			sessionLive: true, cond: &refused, wantDeleted: false,
		},
		{
			name:  "owner deleted and its name reused by a new session, verified while it was live: deleted",
			owner: sessionOwner("sess", "uid-sess-before"), key: "ns1/sess/workshop-draft-render/a.oap",
			sessionLive: true, cond: &verified, wantDeleted: true,
		},
		{
			name:  "owner deleted and its name reused by a new session, never verified: left in place",
			owner: sessionOwner("sess", "uid-sess-before"), key: "ns1/sess/workshop-draft-render/a.oap",
			sessionLive: true, wantDeleted: false,
		},
		{
			name: "owner gone, verified on the generation that was deleted: deleted", owner: sessionOwner("sess", "uid-sess"),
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
			cr.Generation = 2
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

// A render is created by (or for) a live session, so an owning session that is
// not found moments after the render was created is a read racing that
// session's creation, not a verdict. Inside the grace window the render is
// requeued and left Pending with nothing read and no condition recorded; past
// it, the same NotFound is final (the "does not exist" row above).
func TestReconcile_PayloadRefOwnerNotFoundRetriesWithinGrace(t *testing.T) {
	ctx := context.Background()
	store := blobstore.NewMem()
	ref, err := store.Put(ctx, "ns1/fresh/workshop-draft-render/a.html", strings.NewReader("<h1>hi</h1>"))
	require.NoError(t, err)

	cr := ownedRender("ar-fresh", string(ref), sessionOwner("fresh", "uid-fresh"))
	cr.CreationTimestamp = metav1.NewTime(time.Now())
	c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build()
	r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-fresh", Namespace: "ns1"}})
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "a just-created render whose owner is not found yet must be requeued")

	got := &spiceboxv1alpha1.ArtifactRender{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "ar-fresh", Namespace: "ns1"}, got))
	assert.Empty(t, got.Status.Phase, "must not go terminal inside the grace window")
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope))
}

// The owning session is read through APIReader, not the (cached) Client: a
// stale cache must neither vouch for a deleted session's UID nor miss a
// session created moments ago. Here only APIReader holds the session.
func TestReconcile_PayloadRefOwnerReadThroughAPIReader(t *testing.T) {
	ctx := context.Background()
	store := blobstore.NewMem()
	ref, err := store.Put(ctx, "ns1/sess/workshop-draft-render/a.html", strings.NewReader("<h1>hi</h1>"))
	require.NoError(t, err)

	cr := ownedRender("ar-reader", string(ref), sessionOwner("sess", "uid-sess"))
	scheme := testfixtures.NewScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).WithStatusSubresource(cr).Build()
	apiReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(liveSession("sess")).Build()
	r := &artifactrender.Reconciler{Client: c, APIReader: apiReader, Store: store, MaxOutputAbsolute: 10 << 20}
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-reader", Namespace: "ns1"}})
	require.NoError(t, err)

	got := &spiceboxv1alpha1.ArtifactRender{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "ar-reader", Namespace: "ns1"}, got))
	assert.Equal(t, spiceboxv1alpha1.ArtifactRenderPhaseReady, got.Status.Phase, "status=%+v", got.Status)
}

// A render that reached Ready under an operator predating the scope check has
// no PayloadRefInScope condition, so finalize could never delete its
// payloadRef after the session is gone. The first reconcile after upgrade
// verifies it once and records the condition, without re-rendering; deletion
// still never widens to a render that could not be verified.
func TestReconcile_BackfillsPayloadRefScopeOnPreexistingRender(t *testing.T) {
	const priorOutput = "mem://artifactrender/ns1/ar-old/out-from-before"
	cases := []struct {
		name        string
		sessionLive bool
		wantStatus  metav1.ConditionStatus
		wantDeleted bool
	}{
		{name: "session live: PayloadRefInScope=True, payload deleted once the session goes", sessionLive: true, wantStatus: metav1.ConditionTrue, wantDeleted: true},
		{name: "session already gone: PayloadRefInScope=False, payload left orphaned", sessionLive: false, wantStatus: metav1.ConditionFalse, wantDeleted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := blobstore.NewMem()
			ref, err := store.Put(ctx, "ns1/sess/workshop-draft-render/a.html", strings.NewReader("<h1>hi</h1>"))
			require.NoError(t, err)

			cr := ownedRender("ar-old", string(ref), sessionOwner("sess", "uid-sess"))
			cr.Status = spiceboxv1alpha1.ArtifactRenderStatus{
				Phase: spiceboxv1alpha1.ArtifactRenderPhaseReady, OutputRef: priorOutput, OutputMIME: "text/html",
			}
			b := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithObjects(cr).WithStatusSubresource(cr)
			if tc.sessionLive {
				b = b.WithObjects(liveSession("sess"))
			}
			c := b.Build()
			r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
			key := types.NamespacedName{Name: "ar-old", Namespace: "ns1"}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)

			got := &spiceboxv1alpha1.ArtifactRender{}
			require.NoError(t, c.Get(ctx, key, got))
			scoped := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope)
			require.NotNil(t, scoped, "backfill must record PayloadRefInScope")
			assert.Equal(t, tc.wantStatus, scoped.Status)
			assert.Equal(t, spiceboxv1alpha1.ArtifactRenderPhaseReady, got.Status.Phase, "backfill must not change the phase")
			assert.Equal(t, priorOutput, got.Status.OutputRef, "backfill must not re-render")
			base := strings.TrimSuffix(string(ref), "ns1/sess/workshop-draft-render/a.html")
			require.NotEqual(t, string(ref), base, "store ref must end in its key")
			rendered, err := store.Exists(ctx, artifactstore.Ref(base+"artifactrender/ns1/ar-old/out"))
			require.NoError(t, err)
			assert.False(t, rendered, "backfill must not write a new output")

			// The session goes, and the ownerReference cascade deletes the render.
			if tc.sessionLive {
				require.NoError(t, c.Delete(ctx, liveSession("sess")))
			}
			require.NoError(t, c.Delete(ctx, got))
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)

			exists, err := store.Exists(ctx, ref)
			require.NoError(t, err)
			assert.Equal(t, !tc.wantDeleted, exists, "payload bytes present after finalize")
			assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &spiceboxv1alpha1.ArtifactRender{})), "render must still be deleted")
		})
	}
}

// countingStore counts the bytes read out of it.
type countingStore struct {
	artifactstore.Store
	read int64
}

func (s *countingStore) Get(ctx context.Context, ref artifactstore.Ref) (io.ReadCloser, error) {
	rc, err := s.Store.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.TeeReader(rc, (*byteCounter)(&s.read)), rc}, nil
}

type byteCounter int64

func (c *byteCounter) Write(p []byte) (int, error) { *c += byteCounter(len(p)); return len(p), nil }

// The size of a payloadRef object is whatever was stored, so the operator must
// stop at the renderer's limit instead of loading it all to find out.
func TestReconcile_PayloadRefSize(t *testing.T) {
	limit := int(channelassets.MaxWidgetBytes)
	cases := []struct {
		name       string
		size       int
		wantPhase  spiceboxv1alpha1.ArtifactRenderPhase
		wantReason string
	}{
		{name: "exactly the widget limit: Ready", size: limit, wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseReady},
		{name: "one byte over: Failed/PayloadTooLarge", size: limit + 1, wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadTooLarge},
		{name: "far over: Failed/PayloadTooLarge, and not read to the end", size: 4 * limit, wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed, wantReason: spiceboxv1alpha1.ReasonArtifactRenderPayloadTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &countingStore{Store: blobstore.NewMem()}
			ref, err := store.Put(ctx, artifactstore.RenderInputKey("ns1", "sess", "ar-size"), bytes.NewReader(make([]byte, tc.size)))
			require.NoError(t, err)
			cr := ownedRender("ar-size", string(ref), sessionOwner("sess", "uid-sess"))
			cr.Spec.Kind = "mcpui"
			c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).
				WithObjects(cr, liveSession("sess")).WithStatusSubresource(cr).Build()
			r := &artifactrender.Reconciler{Client: c, Store: store}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ar-size", Namespace: "ns1"}})
			require.NoError(t, err)

			got := &spiceboxv1alpha1.ArtifactRender{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "ar-size", Namespace: "ns1"}, got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "status=%+v", got.Status)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason)
			assert.LessOrEqual(t, store.read, int64(limit+1), "bytes read from the store")
		})
	}
}

// A screenshot render reads its stored image like a render input: the
// operator stored it under the owning session's screenshot prefix, and the
// render is named and annotated as that request's screenshot. Anything else
// under that prefix shape is refused.
func TestReconcile_InteractionScreenshotPayloadRefScope(t *testing.T) {
	cases := []struct {
		name      string
		key       string
		rename    string
		wantPhase spiceboxv1alpha1.ArtifactRenderPhase
	}{
		{
			name:      "its session's stored screenshot: Ready, PayloadRefInScope=True",
			key:       artifacts.InteractionScreenshotKey("ns1", "sess", "id-1"),
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseReady,
		},
		{
			name:      "a sibling session's stored screenshot: Failed/PayloadRefOutOfScope",
			key:       artifacts.InteractionScreenshotKey("ns1", "victim", "id-1"),
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed,
		},
		{
			name:      "its session's screenshot, render not named for its request: Failed/PayloadRefOutOfScope",
			key:       artifacts.InteractionScreenshotKey("ns1", "sess", "id-1"),
			rename:    "ar-not-a-screenshot",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed,
		},
		{
			name:      "under the screenshot prefix but not a stored screenshot: Failed/PayloadRefOutOfScope",
			key:       "ns1/sess/interaction-screenshot/id-1/other/page.png",
			wantPhase: spiceboxv1alpha1.ArtifactRenderPhaseFailed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := blobstore.NewMem()
			var png bytes.Buffer
			require.NoError(t, pngenc.Encode(&png, image.NewRGBA(image.Rect(0, 0, 1, 1))))
			ref, err := store.Put(ctx, tc.key, &png)
			require.NoError(t, err)

			cr := artifacts.NewInteractionScreenshotRender("ns1", "sess", "uid-sess", "req-1", "artifact-1", string(ref))
			if tc.rename != "" {
				cr.Name = tc.rename
			}
			cr.Generation = 1
			cr.Finalizers = []string{spiceboxv1alpha1.FinalizerArtifactRender}
			c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).
				WithObjects(cr, liveSession("sess"), liveSession("victim")).WithStatusSubresource(cr).Build()
			r := &artifactrender.Reconciler{Client: c, Store: store, MaxOutputAbsolute: 10 << 20}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cr.Name, Namespace: "ns1"}})
			require.NoError(t, err)

			got := &spiceboxv1alpha1.ArtifactRender{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: "ns1"}, got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "status=%+v", got.Status)
			scoped := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope)
			require.NotNil(t, scoped)
			if tc.wantPhase == spiceboxv1alpha1.ArtifactRenderPhaseReady {
				assert.Equal(t, metav1.ConditionTrue, scoped.Status)
			} else {
				assert.Equal(t, metav1.ConditionFalse, scoped.Status)
				assert.Equal(t, spiceboxv1alpha1.ReasonArtifactRenderPayloadRefOutOfScope, got.Status.FailureReason)
			}
		})
	}
}
