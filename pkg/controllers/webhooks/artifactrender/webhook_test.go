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
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func newWebhook(t *testing.T) *Webhook {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s))
	return New(admission.NewDecoder(s))
}

// render builds the shape every runner path creates — inline payload, owned by
// the named session — and lets a case mutate it.
func render(ns, owner string, mut func(*spiceboxv1alpha1.ArtifactRender)) *spiceboxv1alpha1.ArtifactRender {
	cr := &spiceboxv1alpha1.ArtifactRender{
		TypeMeta: metav1.TypeMeta{APIVersion: spiceboxv1alpha1.SchemeBuilder.GroupVersion.String(), Kind: "ArtifactRender"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "ar-1", Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: spiceboxv1alpha1.SchemeBuilder.GroupVersion.String(),
				Kind:       "AgentSession", Name: owner, UID: "uid-1",
			}},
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
// unrestricted store. So a runner must be bound to its own session and must
// not set payloadRef at all; every other principal passes through to RBAC.
func TestWebhook(t *testing.T) {
	const foreignRef = "mem://ns1/victim/workshop-draft/abc.oap"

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
			name: "runner names a sibling session as owner: denied",
			op:   admissionv1.Create, cr: render("ns1", "victim", nil),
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
