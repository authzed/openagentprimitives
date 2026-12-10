package agentclass_test

// Reconcile-level coverage for AgentClassConditionSubagentsPinned: a class
// that names a subagent without a digest pin, while settings require pinned
// delegation, says so on a condition of its own, stays Valid, and still
// publishes the member.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentclass"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
)

func TestReconcile_SubagentsPinnedCondition(t *testing.T) {
	ctx := context.Background()
	requirePins := true
	clusterSettings := &spiceboxv1alpha1.ClusterAgentSettings{
		ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterAgentSettingsName},
		Spec:       spiceboxv1alpha1.SettingsSpec{Limits: &spiceboxv1alpha1.SettingsLimits{RequireSubagentDigestPins: &requirePins}},
	}
	lead := newClass("demo-lead")
	lead.Spec.Capabilities = map[string]apiextensionsv1.JSON{"subagents": {Raw: []byte(`{}`)}}
	lead.Spec.Subagents = []string{"demo-writer", "demo-coder"}
	c := fakeclient.NewClientBuilder().
		WithScheme(testfixtures.NewScheme(t)).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "llm-creds", Namespace: "default"},
				Data:       map[string][]byte{"api-key": []byte("sk-test")},
			},
			clusterSettings,
			lead,
			newClass("demo-coder"),
			newClass("demo-writer"),
		).
		WithStatusSubresource(&spiceboxv1alpha1.AgentClass{}).
		Build()
	r := &agentclass.Reconciler{Client: c, APIReader: c, MaxDelegationDepth: 3}
	key := types.NamespacedName{Namespace: "default", Name: lead.Name}
	reconcile := func(t *testing.T) spiceboxv1alpha1.AgentClass {
		t.Helper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err, "Reconcile must not error")
		var got spiceboxv1alpha1.AgentClass
		require.NoError(t, c.Get(ctx, key, &got), "Get after reconcile")
		return got
	}
	published := func(ac spiceboxv1alpha1.AgentClass) []string {
		var names []string
		for _, m := range ac.Status.ResolvedSubagents {
			names = append(names, m.Name)
		}
		return names
	}

	got := reconcile(t)
	pinned := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionSubagentsPinned)
	require.NotNil(t, pinned, "SubagentsPinned must always be set")
	assert.Equal(t, metav1.ConditionFalse, pinned.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonSubagentsUnpinned, pinned.Reason)
	assert.Contains(t, pinned.Message, "demo-coder, demo-writer")
	valid := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
	require.NotNil(t, valid)
	assert.Equal(t, metav1.ConditionTrue, valid.Status, "an unpinned member does not block readiness: %s", valid.Message)
	assert.Equal(t, []string{"demo-coder", "demo-writer"}, published(got), "unpinned named members stay published")
	for _, sibling := range []string{
		spiceboxv1alpha1.AgentClassConditionSubagentsCapabilityGranted,
		spiceboxv1alpha1.AgentClassConditionSubagentSelectorEffective,
	} {
		cond := findCondition(got.Status.Conditions, sibling)
		require.NotNil(t, cond, "%s must still be set", sibling)
		assert.Equal(t, metav1.ConditionTrue, cond.Status, "%s is unaffected", sibling)
	}

	requirePins = false
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: spiceboxv1alpha1.ClusterAgentSettingsName}, clusterSettings))
	clusterSettings.Spec.Limits.RequireSubagentDigestPins = &requirePins
	require.NoError(t, c.Update(ctx, clusterSettings), "lift the requirement")

	got = reconcile(t)
	pinned = findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionSubagentsPinned)
	require.NotNil(t, pinned)
	assert.Equal(t, metav1.ConditionTrue, pinned.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonSubagentsPinned, pinned.Reason)
	assert.Equal(t, []string{"demo-coder", "demo-writer"}, published(got))
}
