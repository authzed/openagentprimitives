package agentclass_test

// Reconcile-level coverage for AgentClassConditionSubagentsPinned: a class
// that names a subagent without a digest pin, while settings require pinned
// delegation, says so on a condition of its own, stays Valid, and still
// publishes the member.

import (
	"context"
	"strings"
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

// Every way the digest pin check refuses a named member shows up in three
// places at once: the SubagentsPinned condition, the member's published entry,
// and (through that entry) the agent's instructions. Once the roster and the
// installs are put right, the next reconcile clears all of them.
func TestReconcile_SubagentPinRefusalsArePublishedAndCleared(t *testing.T) {
	ctx := context.Background()
	digest := "sha256:" + strings.Repeat("ab", 32)
	otherDigest := "sha256:" + strings.Repeat("cd", 32)
	requirePins := true
	installedAt := func(name, d string) *spiceboxv1alpha1.AgentClass {
		ac := newClass(name)
		if d != "" {
			ac.Status.OapInstall = &spiceboxv1alpha1.OapInstallStatus{Digest: d, SourceKind: "registry"}
		}
		return ac
	}
	lead := newClass("demo-lead")
	lead.Spec.Capabilities = map[string]apiextensionsv1.JSON{"subagents": {Raw: []byte(`{}`)}}
	lead.Spec.Subagents = []string{
		"demo-unpinned",
		"demo-conflict@" + digest, "demo-conflict@" + otherDigest,
		"demo-unrecorded@" + digest,
		"demo-mismatch@" + digest,
		"demo-fine@" + digest,
	}
	c := fakeclient.NewClientBuilder().
		WithScheme(testfixtures.NewScheme(t)).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "llm-creds", Namespace: "default"},
				Data:       map[string][]byte{"api-key": []byte("sk-test")},
			},
			&spiceboxv1alpha1.ClusterAgentSettings{
				ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterAgentSettingsName},
				Spec:       spiceboxv1alpha1.SettingsSpec{Limits: &spiceboxv1alpha1.SettingsLimits{RequireSubagentDigestPins: &requirePins}},
			},
			lead,
			installedAt("demo-unpinned", digest),
			installedAt("demo-conflict", digest),
			installedAt("demo-unrecorded", ""),
			installedAt("demo-mismatch", otherDigest),
			installedAt("demo-fine", digest),
		).
		WithStatusSubresource(&spiceboxv1alpha1.AgentClass{}).
		Build()
	r := &agentclass.Reconciler{Client: c, APIReader: c, MaxDelegationDepth: 3}
	key := types.NamespacedName{Namespace: "default", Name: lead.Name}
	reconcile := func(t *testing.T) (map[string]spiceboxv1alpha1.SubagentPinRefusal, *metav1.Condition, *metav1.Condition) {
		t.Helper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err, "Reconcile must not error")
		var got spiceboxv1alpha1.AgentClass
		require.NoError(t, c.Get(ctx, key, &got), "Get after reconcile")
		refusals := map[string]spiceboxv1alpha1.SubagentPinRefusal{}
		for _, m := range got.Status.ResolvedSubagents {
			refusals[m.Name] = m.Refusal
		}
		return refusals,
			findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionSubagentsPinned),
			findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
	}

	refusals, pinned, valid := reconcile(t)
	assert.Equal(t, map[string]spiceboxv1alpha1.SubagentPinRefusal{
		"demo-unpinned":   spiceboxv1alpha1.SubagentPinRefusalRequired,
		"demo-conflict":   spiceboxv1alpha1.SubagentPinRefusalConflict,
		"demo-unrecorded": spiceboxv1alpha1.SubagentPinRefusalUnrecorded,
		"demo-mismatch":   spiceboxv1alpha1.SubagentPinRefusalMismatch,
		"demo-fine":       "",
	}, refusals, "every named member stays published, each refused one with its reason")
	require.NotNil(t, valid)
	assert.Equal(t, metav1.ConditionTrue, valid.Status, "refused members do not block readiness: %s", valid.Message)
	require.NotNil(t, pinned)
	assert.Equal(t, metav1.ConditionFalse, pinned.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonSubagentPinsRefused, pinned.Reason)
	for _, name := range []string{"demo-unpinned", "demo-conflict", "demo-unrecorded", "demo-mismatch"} {
		assert.Contains(t, pinned.Message, name)
	}
	assert.NotContains(t, pinned.Message, "demo-fine")
	assert.Contains(t, pinned.Message, "demo-unrecorded (install each from a bundle with oap agent install, or drop the pin)",
		"an unrecorded class is told to install it or drop the pin, as its denial says")
	assert.NotContains(t, pinned.Message, "installed with",
		"no class is told to copy an install digest: an unrecorded one has none")

	// Put it right: pin the unpinned entry, drop the contradictory pin, record
	// the missing install digest, and reinstall the mismatched class.
	var current spiceboxv1alpha1.AgentClass
	require.NoError(t, c.Get(ctx, key, &current))
	current.Spec.Subagents = []string{
		"demo-unpinned@" + digest, "demo-conflict@" + digest, "demo-unrecorded@" + digest, "demo-mismatch@" + digest, "demo-fine@" + digest,
	}
	require.NoError(t, c.Update(ctx, &current), "fix the roster")
	for _, name := range []string{"demo-unrecorded", "demo-mismatch"} {
		var member spiceboxv1alpha1.AgentClass
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &member))
		member.Status.OapInstall = &spiceboxv1alpha1.OapInstallStatus{Digest: digest, SourceKind: "registry"}
		require.NoError(t, c.Status().Update(ctx, &member), "record %s's install digest", name)
	}

	refusals, pinned, _ = reconcile(t)
	for name, refusal := range refusals {
		assert.Empty(t, refusal, "%s is callable again and loses its mark", name)
	}
	assert.Len(t, refusals, 5)
	require.NotNil(t, pinned)
	assert.Equal(t, metav1.ConditionTrue, pinned.Status, pinned.Message)
	assert.Equal(t, spiceboxv1alpha1.ReasonSubagentsPinned, pinned.Reason)
}
