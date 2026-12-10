// pkg/controllers/agentclass/identity_in_use_condition_test.go
//
// Reconcile-level coverage for AgentClassConditionAgentIdentityInUse: a class
// that binds an AgentIdentity carrying credentials but offers no tool to use
// them still reconciles Valid=True — the condition warns (and the monitoring
// watcher posts it) without blocking readiness.
package agentclass_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentclass"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
)

// readyConditions is the Valid=True status every referenced object needs for
// the class to reconcile far enough to set AgentIdentityInUse.
func readyConditions() []metav1.Condition {
	return []metav1.Condition{{
		Type: "Valid", Status: metav1.ConditionTrue, Reason: "Valid",
		LastTransitionTime: metav1.Now(),
	}}
}

func inUseIdentity(name string, credNames ...string) *spiceboxv1alpha1.AgentIdentity {
	ai := &spiceboxv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	}
	for _, n := range credNames {
		ai.Spec.Credentials = append(ai.Spec.Credentials, spiceboxv1alpha1.AgentCredential{
			Name: n,
			Type: "static",
			Static: &spiceboxv1alpha1.StaticCredentialSource{
				SecretRef: spiceboxv1alpha1.SecretKeyRef{Name: n + "-secret", Key: "token"},
			},
		})
	}
	ai.Status.Conditions = readyConditions()
	return ai
}

// Tool fixtures a class can reference. Each is Valid=True and needs no
// credential, so a class holding one reconciles to Valid=True.
func demoMCPServer() *spiceboxv1alpha1.MCPServer {
	s := &spiceboxv1alpha1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "demo-mcp", Namespace: "default"}}
	s.Status.Conditions = readyConditions()
	return s
}

func demoSidecarToolbox() *spiceboxv1alpha1.SidecarToolbox {
	tb := &spiceboxv1alpha1.SidecarToolbox{ObjectMeta: metav1.ObjectMeta{Name: "demo-box", Namespace: "default"}}
	tb.Status.Conditions = readyConditions()
	return tb
}

func demoSpiceboxClass() *spiceboxv1alpha1.SpiceboxClass {
	c := &spiceboxv1alpha1.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "demo-sandbox"}}
	c.Status.Conditions = readyConditions()
	return c
}

// identityInUseFixture is the fake cluster and reconciler for one class, kept
// so a test can reconcile, change the cluster, and reconcile again.
type identityInUseFixture struct {
	c client.Client
	r *agentclass.Reconciler
}

func newIdentityInUseFixture(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) *identityInUseFixture {
	t.Helper()
	placeholder := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "placeholder", Namespace: "default"},
		Data:       map[string][]byte{"api-key": []byte("unused")},
	}
	b := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).
		WithStatusSubresource(&spiceboxv1alpha1.AgentClass{}).
		WithObjects(append([]client.Object{placeholder}, objs...)...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	c := b.Build()
	return &identityInUseFixture{c: c, r: &agentclass.Reconciler{Client: c, AllowTestProvider: true, MaxDelegationDepth: 5}}
}

func (f *identityInUseFixture) reconcile(t *testing.T, className string) *spiceboxv1alpha1.AgentClass {
	t.Helper()
	key := types.NamespacedName{Name: className, Namespace: "default"}
	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err, "Reconcile must not return an error")
	var got spiceboxv1alpha1.AgentClass
	require.NoError(t, f.c.Get(context.Background(), key, &got))
	return &got
}

func requireValidTrue(t *testing.T, got *spiceboxv1alpha1.AgentClass) {
	t.Helper()
	validCond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
	require.NotNil(t, validCond, "Valid condition must be set")
	require.Equal(t, metav1.ConditionTrue, validCond.Status,
		"the class must reconcile Valid=True; an unused AgentIdentity must NEVER block it — reason=%s msg=%q", validCond.Reason, validCond.Message)
}

func TestAgentClass_AgentIdentityInUseCondition(t *testing.T) {
	mcpRef := []spiceboxv1alpha1.AgentClassMCPServerRef{{Name: "demo", Ref: "demo-mcp"}}
	sidecarRef := []spiceboxv1alpha1.AgentClassSidecarToolboxRef{{Name: "demo", Ref: "demo-box"}}
	bundle := []spiceboxv1alpha1.ToolBundle{{Name: "demo", Class: "demo-sandbox"}}
	ownIdentityBundle := []spiceboxv1alpha1.ToolBundle{{Name: "demo", Class: "demo-sandbox", AgentIdentity: "bundle-id"}}

	cases := []struct {
		name        string
		mutate      func(*spiceboxv1alpha1.AgentClassSpec)
		identityRef string
		identity    *spiceboxv1alpha1.AgentIdentity
		extra       []client.Object
		wantStatus  metav1.ConditionStatus
		wantReason  string
		// wantMsg / wantNotMsg are substrings the False message must / must not hold.
		wantMsg    []string
		wantNotMsg []string
	}{
		{
			name:       "no agentIdentity: condition True",
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonAgentIdentityInUse,
		},
		{
			name:        "identity with no credentials, no tools: condition True (nothing wasted)",
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id"),
			wantStatus:  metav1.ConditionTrue,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityInUse,
		},
		{
			name:        "identity not found, no tools: condition True (nothing bound)",
			identityRef: "missing-id",
			wantStatus:  metav1.ConditionTrue,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityInUse,
		},
		{
			name:        "identity with credentials, no tools: condition False/AgentIdentityUnused advising to drop it, class still Valid=True",
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			wantStatus:  metav1.ConditionFalse,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityUnused,
			wantMsg:     []string{"upstream-token", "drop spec.agentIdentity"},
		},
		{
			name:        "identity with credentials, identityMode ask, no tools: condition False without advising to drop the required identity",
			mutate:      func(s *spiceboxv1alpha1.AgentClassSpec) { s.IdentityMode = spiceboxv1alpha1.IdentityModeAsk },
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			wantStatus:  metav1.ConditionFalse,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityUnused,
			wantMsg:     []string{"upstream-token", "identityMode ask requires spec.agentIdentity"},
			wantNotMsg:  []string{"or drop spec.agentIdentity"},
		},
		{
			name:        "identity with credentials plus an MCPServer: condition True",
			mutate:      func(s *spiceboxv1alpha1.AgentClassSpec) { s.MCPServers = mcpRef },
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			extra:       []client.Object{demoMCPServer()},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityInUse,
		},
		{
			name:        "identity with credentials plus a ToolBundle: condition True",
			mutate:      func(s *spiceboxv1alpha1.AgentClassSpec) { s.ToolBundles = bundle },
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			extra:       []client.Object{demoSpiceboxClass()},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityInUse,
		},
		{
			name:        "identity with credentials plus a SidecarToolbox: condition True",
			mutate:      func(s *spiceboxv1alpha1.AgentClassSpec) { s.SidecarToolboxes = sidecarRef },
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			extra:       []client.Object{demoSidecarToolbox()},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityInUse,
		},
		{
			name:        "identity with credentials, only a ToolBundle naming its own identity: condition False naming the override",
			mutate:      func(s *spiceboxv1alpha1.AgentClassSpec) { s.ToolBundles = ownIdentityBundle },
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			extra:       []client.Object{demoSpiceboxClass(), inUseIdentity("bundle-id")},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityUnused,
			wantMsg:     []string{"every ToolBundle names its own agentIdentity"},
		},
		{
			name: "identity with credentials, userPassthrough with an MCPServer: condition False naming passthrough",
			mutate: func(s *spiceboxv1alpha1.AgentClassSpec) {
				s.IdentityMode = spiceboxv1alpha1.IdentityModeUserPassthrough
				s.MCPServers = mcpRef
			},
			identityRef: "demo-id",
			identity:    inUseIdentity("demo-id", "upstream-token"),
			extra:       []client.Object{demoMCPServer()},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  spiceboxv1alpha1.ReasonAgentIdentityUnused,
			wantMsg:     []string{"userPassthrough", "drop spec.agentIdentity"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := rosterClass("ac-identity-in-use", nil, nil)
			ac.Spec.AgentIdentity = tc.identityRef
			if tc.mutate != nil {
				tc.mutate(&ac.Spec)
			}
			objs := append([]client.Object{ac}, tc.extra...)
			if tc.identity != nil {
				objs = append(objs, tc.identity)
			}
			got := newIdentityInUseFixture(t, nil, objs...).reconcile(t, ac.Name)
			requireValidTrue(t, got)

			cond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionAgentIdentityInUse)
			require.NotNil(t, cond, "AgentClassConditionAgentIdentityInUse must be set on a Valid class")
			assert.Equal(t, tc.wantStatus, cond.Status, "reason=%s msg=%q", cond.Reason, cond.Message)
			assert.Equal(t, tc.wantReason, cond.Reason)
			for _, s := range tc.wantMsg {
				assert.Contains(t, cond.Message, s)
			}
			for _, s := range tc.wantNotMsg {
				assert.NotContains(t, cond.Message, s)
			}
		})
	}
}

// A read failure other than NotFound must leave the condition exactly as it
// was: flipping it either way on a transient error would make the monitoring
// watcher post a warning, or clear one, that nothing in the spec justified.
func TestAgentClass_AgentIdentityInUse_ReadErrorLeavesConditionUnchanged(t *testing.T) {
	ac := rosterClass("ac-identity-in-use", nil, nil)
	ac.Spec.AgentIdentity = "demo-id"
	preset := metav1.Condition{
		Type:               spiceboxv1alpha1.AgentClassConditionAgentIdentityInUse,
		Status:             metav1.ConditionFalse,
		Reason:             spiceboxv1alpha1.ReasonAgentIdentityUnused,
		Message:            "preset before the failing read",
		LastTransitionTime: metav1.Now(),
	}
	ac.Status.Conditions = []metav1.Condition{preset}

	funcs := &interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*spiceboxv1alpha1.AgentIdentity); ok {
				return errors.New("apiserver unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	got := newIdentityInUseFixture(t, funcs, ac, inUseIdentity("demo-id", "upstream-token")).reconcile(t, ac.Name)
	requireValidTrue(t, got)

	cond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionAgentIdentityInUse)
	require.NotNil(t, cond, "the preset condition must survive the reconcile")
	assert.Equal(t, preset.Status, cond.Status)
	assert.Equal(t, preset.Reason, cond.Reason)
	assert.Equal(t, preset.Message, cond.Message)
}

// Adding the tool that consumes the identity clears the warning on the next
// reconcile: the condition is derived from the spec every time, not latched.
func TestAgentClass_AgentIdentityInUse_FlipsFalseToTrueWhenAToolIsAdded(t *testing.T) {
	ac := rosterClass("ac-identity-in-use", nil, nil)
	ac.Spec.AgentIdentity = "demo-id"
	f := newIdentityInUseFixture(t, nil, ac, inUseIdentity("demo-id", "upstream-token"), demoSidecarToolbox())

	got := f.reconcile(t, ac.Name)
	cond := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionAgentIdentityInUse)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status, "precondition: no tool yet, so the identity is unused")

	got.Spec.SidecarToolboxes = []spiceboxv1alpha1.AgentClassSidecarToolboxRef{{Name: "demo", Ref: "demo-box"}}
	got.Generation++
	require.NoError(t, f.c.Update(context.Background(), got), "add the SidecarToolbox to the class")

	got = f.reconcile(t, ac.Name)
	requireValidTrue(t, got)
	cond = findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionAgentIdentityInUse)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "reason=%s msg=%q", cond.Reason, cond.Message)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentIdentityInUse, cond.Reason)
}
