package agentclass_test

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
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentclass"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
)

// frontDoorClass selects every class labelled delegable and may delegate.
func frontDoorClass(name string) *spiceboxv1alpha1.AgentClass {
	ac := newClass(name)
	ac.Spec.Capabilities = map[string]apiextensionsv1.JSON{"subagents": {Raw: []byte(`{}`)}}
	ac.Spec.SubagentSelector = &spiceboxv1alpha1.SubagentSelector{
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}},
	}
	return ac
}

func delegableClass(name, description string) *spiceboxv1alpha1.AgentClass {
	ac := newClass(name)
	ac.Labels = map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}
	ac.Spec.Description = description
	return ac
}

// namingSubagents gives a class a named roster of its own.
func namingSubagents(ac *spiceboxv1alpha1.AgentClass, names ...string) *spiceboxv1alpha1.AgentClass {
	ac.Spec.Subagents = names
	return ac
}

func TestReconcile_SubagentSelector_PublishesResolvedRoster(t *testing.T) {
	cases := []struct {
		name      string
		front     *spiceboxv1alpha1.AgentClass
		others    []client.Object
		wantValid metav1.ConditionStatus
		wantNames []string
		wantMsg   string
	}{
		{
			name:      "labelled siblings are published, the unlabelled one is not: Valid=True",
			front:     frontDoorClass("demo-front"),
			others:    []client.Object{delegableClass("demo-coder", "Fixes code."), newClass("demo-private")},
			wantValid: metav1.ConditionTrue,
			wantNames: []string{"demo-coder"},
		},
		{
			name:      "selector matching nothing yet: Valid=True, nothing published",
			front:     frontDoorClass("demo-front"),
			wantValid: metav1.ConditionTrue,
		},
		{
			name: "front door carrying its own label: not a self-cycle, Valid=True",
			front: func() *spiceboxv1alpha1.AgentClass {
				ac := frontDoorClass("demo-front")
				ac.Labels = map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}
				return ac
			}(),
			others:    []client.Object{delegableClass("demo-coder", "Fixes code.")},
			wantValid: metav1.ConditionTrue,
			wantNames: []string{"demo-coder"},
		},
		{
			name: "two labelled front doors selecting each other: Valid=False/RosterInvalid as a cycle",
			front: func() *spiceboxv1alpha1.AgentClass {
				ac := frontDoorClass("demo-front")
				ac.Labels = map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}
				return ac
			}(),
			others: []client.Object{func() *spiceboxv1alpha1.AgentClass {
				ac := frontDoorClass("demo-other")
				ac.Labels = map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}
				return ac
			}()},
			wantValid: metav1.ConditionFalse,
			wantMsg:   "cycle",
		},
		{
			// The front door fails closed, healthy member and all: one selected
			// member with a broken roster of its own is a broken graph.
			name:  "labelled specialist naming a missing class: Valid=False/RosterInvalid naming the path through it",
			front: frontDoorClass("demo-front"),
			others: []client.Object{
				namingSubagents(delegableClass("demo-coder", "Fixes code."), "demo-ghost"),
				delegableClass("demo-writer", "Drafts prose."),
			},
			wantValid: metav1.ConditionFalse,
			wantMsg:   `subagent "demo-ghost" is not an AgentClass in this namespace (delegation path [demo-front demo-coder demo-ghost])`,
		},
		{
			name:  "labelled specialist whose own chain is too deep: Valid=False/RosterInvalid naming the path",
			front: frontDoorClass("demo-front"),
			others: []client.Object{
				namingSubagents(delegableClass("demo-coder", "Fixes code."), "demo-level2"),
				namingSubagents(newClass("demo-level2"), "demo-level3"),
				namingSubagents(newClass("demo-level3"), "demo-level4"),
				newClass("demo-level4"),
				delegableClass("demo-writer", "Drafts prose."),
			},
			wantValid: metav1.ConditionFalse,
			wantMsg:   "delegation path [demo-front demo-coder demo-level2 demo-level3 demo-level4] exceeds the maximum delegation depth of 3",
		},
		{
			name: "selector with only an exclusion: Valid=False, it would match classes that carry no label",
			front: func() *spiceboxv1alpha1.AgentClass {
				ac := frontDoorClass("demo-front")
				ac.Spec.SubagentSelector.Selector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "retired", Operator: metav1.LabelSelectorOpDoesNotExist},
				}}
				return ac
			}(),
			others:    []client.Object{newClass("demo-private")},
			wantValid: metav1.ConditionFalse,
			wantMsg:   "only excludes",
		},
		{
			name: "selector emptied after a roster was published: Valid=False and the stale roster is cleared",
			front: func() *spiceboxv1alpha1.AgentClass {
				ac := frontDoorClass("demo-front")
				ac.Spec.SubagentSelector.Selector = metav1.LabelSelector{}
				ac.Status.ResolvedSubagents = []spiceboxv1alpha1.ResolvedSubagent{{Name: "demo-coder", Modes: []string{"single_turn"}}}
				return ac
			}(),
			others:    []client.Object{delegableClass("demo-coder", "Fixes code.")},
			wantValid: metav1.ConditionFalse,
			wantMsg:   "match every AgentClass",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reconcileClass(t, tc.front, tc.others...)
			valid := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
			require.NotNil(t, valid)
			assert.Equal(t, tc.wantValid, valid.Status, "Valid message: %s", valid.Message)
			if tc.wantMsg != "" {
				assert.Equal(t, spiceboxv1alpha1.ReasonRosterInvalid, valid.Reason)
				assert.Contains(t, valid.Message, tc.wantMsg)
				assert.Empty(t, got.Status.ResolvedSubagents, "an invalid class publishes no roster")
				return
			}
			var names []string
			for _, m := range got.Status.ResolvedSubagents {
				names = append(names, m.Name)
			}
			assert.Equal(t, tc.wantNames, names)
		})
	}
}

// Settings that require digest-pinned delegation refuse every delegation to a
// class reached only through the selector, so such a class is neither published
// nor (through status) listed in the agent's instructions, and the class says
// so on a condition of its own. A named member is listed as before, and the
// selected ones come back once the requirement is lifted.
func TestReconcile_SubagentSelector_DigestPinsRequired(t *testing.T) {
	ctx := context.Background()
	requirePins := true
	clusterSettings := &spiceboxv1alpha1.ClusterAgentSettings{
		ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterAgentSettingsName},
		Spec:       spiceboxv1alpha1.SettingsSpec{Limits: &spiceboxv1alpha1.SettingsLimits{RequireSubagentDigestPins: &requirePins}},
	}
	front := namingSubagents(frontDoorClass("demo-front"), "demo-writer")
	c := fakeclient.NewClientBuilder().
		WithScheme(testfixtures.NewScheme(t)).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "llm-creds", Namespace: "default"},
				Data:       map[string][]byte{"api-key": []byte("sk-test")},
			},
			clusterSettings,
			front,
			delegableClass("demo-coder", "Fixes code."),
			newClass("demo-writer"),
		).
		WithStatusSubresource(&spiceboxv1alpha1.AgentClass{}).
		Build()
	r := &agentclass.Reconciler{Client: c, APIReader: c, MaxDelegationDepth: 3}
	key := types.NamespacedName{Namespace: "default", Name: front.Name}
	reconcile := func(t *testing.T) (names []string, effective *metav1.Condition, valid *metav1.Condition) {
		t.Helper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err, "Reconcile must not error")
		var got spiceboxv1alpha1.AgentClass
		require.NoError(t, c.Get(ctx, key, &got), "Get after reconcile")
		for _, m := range got.Status.ResolvedSubagents {
			names = append(names, m.Name)
		}
		return names,
			findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionSubagentSelectorEffective),
			findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
	}

	names, effective, valid := reconcile(t)
	assert.Equal(t, []string{"demo-writer"}, names, "pins required: the selector-only member is not published, the named one still is")
	require.NotNil(t, valid)
	assert.Equal(t, metav1.ConditionTrue, valid.Status, "an inert selector does not block readiness: %s", valid.Message)
	require.NotNil(t, effective)
	assert.Equal(t, metav1.ConditionFalse, effective.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonSubagentSelectorPinsRequired, effective.Reason)

	requirePins = false
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: spiceboxv1alpha1.ClusterAgentSettingsName}, clusterSettings))
	clusterSettings.Spec.Limits.RequireSubagentDigestPins = &requirePins
	require.NoError(t, c.Update(ctx, clusterSettings), "lift the requirement")

	names, effective, _ = reconcile(t)
	assert.Equal(t, []string{"demo-coder", "demo-writer"}, names, "requirement lifted: the selected member is published again")
	require.NotNil(t, effective)
	assert.Equal(t, metav1.ConditionTrue, effective.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonSubagentSelectorEffective, effective.Reason)
}
