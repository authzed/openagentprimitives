package agentclass_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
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
