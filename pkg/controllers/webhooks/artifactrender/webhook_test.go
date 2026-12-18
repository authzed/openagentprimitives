package artifactrender

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// liveUID is the UID of the live AgentSession ns1/sess that newWebhook seeds;
// render stamps it on the owner ref so the default shape is the runner's own.
const liveUID types.UID = "uid-1"

func newWebhook(t *testing.T) *Webhook {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s))
	live := func(name string, uid types.UID) *spiceboxv1alpha1.AgentSession {
		return &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns1", UID: uid}}
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(live("sess", liveUID), live("victim", "uid-victim")).Build()
	return New(c, blobstore.NewMem(), admission.NewDecoder(s))
}

func sessionRef(apiVersion, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: "AgentSession", Name: name, UID: uid}
}

// render builds the shape every runner path creates — inline payload, owned by
// the named session — and lets a case mutate it.
func render(ns, owner string, mut func(*spiceboxv1alpha1.ArtifactRender)) *spiceboxv1alpha1.ArtifactRender {
	cr := &spiceboxv1alpha1.ArtifactRender{
		TypeMeta: metav1.TypeMeta{APIVersion: spiceboxv1alpha1.SchemeBuilder.GroupVersion.String(), Kind: "ArtifactRender"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "ar-1", Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{
				sessionRef(spiceboxv1alpha1.SchemeBuilder.GroupVersion.String(), owner, liveUID),
			},
		},
		Spec: spiceboxv1alpha1.ArtifactRenderSpec{Kind: "html", Payload: []byte("<h1>hi</h1>")},
	}
	if mut != nil {
		mut(cr)
	}
	return cr
}

func request(t *testing.T, op admissionv1.Operation, cr *spiceboxv1alpha1.ArtifactRender, username string) admission.Request {
	t.Helper()
	raw, err := json.Marshal(cr)
	require.NoError(t, err)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op,
		Namespace: cr.Namespace,
		Object:    runtime.RawExtension{Raw: raw},
		OldObject: runtime.RawExtension{Raw: raw},
		UserInfo:  authenticationv1.UserInfo{Username: username},
	}}
}

func runnerOf(ns, session string) string {
	return saUsernamePrefix + ns + ":" + session + runnerSASuffix
}

// A runner's ServiceAccount can create any ArtifactRender spec in its
// namespace, and the operator reads and deletes spec.payloadRef with its own
// unrestricted store. So a runner must be bound to its own session and may set
// payloadRef only to the input it uploaded for that same render; every other principal passes through to RBAC.
func TestWebhook(t *testing.T) {
	const foreignRef = "mem://ns1/victim/workshop-draft/abc.oap"
	gv := spiceboxv1alpha1.SchemeBuilder.GroupVersion.String()
	own := sessionRef(gv, "sess", liveUID)
	sibling := sessionRef(gv, "victim", "uid-victim")
	withOwners := func(refs ...metav1.OwnerReference) func(*spiceboxv1alpha1.ArtifactRender) {
		return func(cr *spiceboxv1alpha1.ArtifactRender) { cr.OwnerReferences = refs }
	}

	withRef := func(ref string) func(*spiceboxv1alpha1.ArtifactRender) {
		return func(cr *spiceboxv1alpha1.ArtifactRender) { cr.Spec.Payload, cr.Spec.PayloadRef = nil, ref }
	}

	cases := []struct {
		name     string
		op       admissionv1.Operation
		cr       *spiceboxv1alpha1.ArtifactRender
		username string
		allowed  bool
	}{
		{
			name: "runner, own session, inline payload: allowed",
			op:   admissionv1.Create, cr: render("ns1", "sess", nil),
			username: runnerOf("ns1", "sess"), allowed: true,
		},
		{
			name: "runner sets payloadRef to another session's artifact: denied",
			op:   admissionv1.Create,
			cr: render("ns1", "sess", func(cr *spiceboxv1alpha1.ArtifactRender) {
				cr.Spec.Payload, cr.Spec.PayloadRef = nil, foreignRef
			}),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner sets payloadRef even under its own prefix: denied",
			op:   admissionv1.Create,
			cr: render("ns1", "sess", func(cr *spiceboxv1alpha1.ArtifactRender) {
				cr.Spec.Payload, cr.Spec.PayloadRef = nil, "mem://ns1/sess/x"
			}),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner names the input it uploaded for this render: allowed",
			op:   admissionv1.Create, cr: render("ns1", "sess", withRef("mem://_render-input/ns1/sess/ar-1")),
			username: runnerOf("ns1", "sess"), allowed: true,
		},
		{
			name: "runner names the input it uploaded for another of its renders: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", withRef("mem://_render-input/ns1/sess/ar-2")),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner names a sibling's uploaded input for a render of the same name: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", withRef("mem://_render-input/ns1/victim/ar-1")),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner names its uploaded input but owns the render as a sibling: denied",
			op:   admissionv1.Create, cr: render("ns1", "victim", withRef("mem://_render-input/ns1/sess/ar-1")),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner names a sibling session as owner: denied",
			op:   admissionv1.Create, cr: render("ns1", "victim", nil),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner adds a sibling as a second AgentSession owner after its own: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", withOwners(own, sibling)),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner adds a sibling as a second AgentSession owner before its own: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", withOwners(sibling, own)),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name:     "runner adds a foreign-group AgentSession owner beside its own: denied",
			op:       admissionv1.Create,
			cr:       render("ns1", "sess", withOwners(own, sessionRef("other.io/v1", "victim", "uid-victim"))),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner names the sibling as sole owner with the sibling's real UID: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", withOwners(sibling)),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner's own session name with a UID that is not the live session's: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", withOwners(sessionRef(gv, "sess", "uid-stale"))),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner's own session is not live: denied",
			op:   admissionv1.Create, cr: render("ns1", "gone", withOwners(sessionRef(gv, "gone", liveUID))),
			username: runnerOf("ns1", "gone"), allowed: false,
		},
		{
			name: "runner adds an owner of another kind beside its own session: denied",
			op:   admissionv1.Create,
			cr: render("ns1", "sess", withOwners(own,
				metav1.OwnerReference{APIVersion: gv, Kind: "SubagentRequest", Name: "sr", UID: "uid-sr"})),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner creates with no AgentSession owner: denied",
			op:   admissionv1.Create,
			cr: render("ns1", "sess", func(cr *spiceboxv1alpha1.ArtifactRender) {
				cr.OwnerReferences = nil
			}),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner from another namespace with a matching session name: denied",
			op:   admissionv1.Create, cr: render("ns2", "sess", nil),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "runner-shaped username with no namespace: denied",
			op:   admissionv1.Create, cr: render("ns1", "sess", nil),
			username: saUsernamePrefix + "sess" + runnerSASuffix, allowed: false,
		},
		{
			name: "runner UPDATE adding a payloadRef: denied",
			op:   admissionv1.Update,
			cr: render("ns1", "sess", func(cr *spiceboxv1alpha1.ArtifactRender) {
				cr.Spec.Payload, cr.Spec.PayloadRef = nil, foreignRef
			}),
			username: runnerOf("ns1", "sess"), allowed: false,
		},
		{
			name: "non-runner (the workshop draft route) setting payloadRef: allowed",
			op:   admissionv1.Create,
			cr: render("ns1", "sess", func(cr *spiceboxv1alpha1.ArtifactRender) {
				cr.Spec.Payload, cr.Spec.PayloadRef = nil, "mem://ns1/sess/workshop-draft-render/a.oap"
			}),
			username: "system:serviceaccount:agentprimitives-system:spicebox-webd", allowed: true,
		},
		{
			name: "runner DELETE: allowed (no object to check)",
			op:   admissionv1.Delete, cr: render("ns1", "victim", nil),
			username: runnerOf("ns1", "sess"), allowed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := newWebhook(t).Handle(context.Background(), request(t, tc.op, tc.cr, tc.username))
			assert.Equal(t, tc.allowed, resp.Allowed, "response: %+v", resp.Result)
		})
	}
}

// A nil reader cannot establish the owner's UID, so the webhook must deny a
// runner rather than skip the check.
func TestWebhook_NilReaderDeniesRunner(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s))
	w := New(nil, blobstore.NewMem(), admission.NewDecoder(s))
	resp := w.Handle(context.Background(), request(t, admissionv1.Create, render("ns1", "sess", nil), runnerOf("ns1", "sess")))
	assert.False(t, resp.Allowed, "response: %+v", resp.Result)
}

// Without a store no ref can be resolved, so the webhook must refuse one that
// would otherwise be the runner's own.
func TestWebhook_NilStoreDeniesRunnerPayloadRef(t *testing.T) {
	w := newWebhook(t)
	w.store = nil
	cr := render("ns1", "sess", func(cr *spiceboxv1alpha1.ArtifactRender) {
		cr.Spec.Payload, cr.Spec.PayloadRef = nil, "mem://_render-input/ns1/sess/ar-1"
	})
	resp := w.Handle(context.Background(), request(t, admissionv1.Create, cr, runnerOf("ns1", "sess")))
	assert.False(t, resp.Allowed, "response: %+v", resp.Result)
}
