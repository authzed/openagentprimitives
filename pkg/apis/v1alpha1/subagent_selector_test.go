package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAgentClass_SelectsSubagent(t *testing.T) {
	front := &AgentClass{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "front", Labels: map[string]string{LabelDelegable: "true"}},
		Spec: AgentClassSpec{SubagentSelector: &SubagentSelector{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{LabelDelegable: "true"}},
		}},
	}
	labelled := map[string]string{LabelDelegable: "true"}
	cases := []struct {
		name  string
		child *AgentClass
		want  bool
	}{
		{"labelled sibling: selected", &AgentClass{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "coder", Labels: labelled}}, true},
		{"unlabelled sibling: not selected", &AgentClass{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "coder"}}, false},
		{"labelled class in another namespace: not selected", &AgentClass{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "coder", Labels: labelled}}, false},
		{"the class itself, though labelled: not selected", front, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := front.SelectsSubagent(tc.child)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAgentClass_PermittedSubagentModesFor(t *testing.T) {
	ac := &AgentClass{Spec: AgentClassSpec{
		Subagents:     []string{"named"},
		SubagentModes: map[string][]string{"named": {SubagentModeTask}},
		SubagentSelector: &SubagentSelector{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}},
			Modes:    []string{SubagentModeChat, "bogus"},
		},
	}}
	cases := []struct {
		name     string
		child    string
		selected bool
		want     []string
	}{
		{"neither named nor selected: nil, fails closed", "stranger", false, nil},
		{"named only: its own modes", "named", false, []string{SubagentModeSingleTurn, SubagentModeTask}},
		{"selected only: single_turn plus selector modes, bogus dropped", "matched", true, []string{SubagentModeSingleTurn, SubagentModeChat}},
		{"named and selected: union", "named", true, []string{SubagentModeSingleTurn, SubagentModeTask, SubagentModeChat}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ac.PermittedSubagentModesFor(tc.child, tc.selected))
		})
	}
}

// A selector is the delegating class's half of a two-sided opt-in, so it must
// carry at least one requirement a class can only meet by being labelled.
func TestSubagentSelector_Compile(t *testing.T) {
	expr := func(op metav1.LabelSelectorOperator, values ...string) metav1.LabelSelectorRequirement {
		return metav1.LabelSelectorRequirement{Key: "team", Operator: op, Values: values}
	}
	labelled := map[string]string{LabelDelegable: "true", "team": "docs"}
	cases := []struct {
		name     string
		selector metav1.LabelSelector
		wantErr  error
	}{
		{name: "empty: refused as matching every class", wantErr: ErrEmptySubagentSelector},
		{name: "matchLabels alone: accepted",
			selector: metav1.LabelSelector{MatchLabels: map[string]string{LabelDelegable: "true"}}},
		{name: "In alone: accepted",
			selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{expr(metav1.LabelSelectorOpIn, "docs")}}},
		{name: "Exists alone: accepted",
			selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{expr(metav1.LabelSelectorOpExists)}}},
		{name: "DoesNotExist alone: refused as only excluding",
			selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "retired", Operator: metav1.LabelSelectorOpDoesNotExist},
			}},
			wantErr: ErrNegativeOnlySubagentSelector},
		{name: "NotIn alone: refused as only excluding",
			selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{expr(metav1.LabelSelectorOpNotIn, "internal")}},
			wantErr:  ErrNegativeOnlySubagentSelector},
		{name: "NotIn and DoesNotExist together: refused as only excluding",
			selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				expr(metav1.LabelSelectorOpNotIn, "internal"),
				{Key: "retired", Operator: metav1.LabelSelectorOpDoesNotExist},
			}},
			wantErr: ErrNegativeOnlySubagentSelector},
		{name: "matchLabels plus an exclusion: accepted",
			selector: metav1.LabelSelector{
				MatchLabels:      map[string]string{LabelDelegable: "true"},
				MatchExpressions: []metav1.LabelSelectorRequirement{expr(metav1.LabelSelectorOpNotIn, "internal")},
			}},
		{name: "Exists plus an exclusion: accepted",
			selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				expr(metav1.LabelSelectorOpExists),
				{Key: "retired", Operator: metav1.LabelSelectorOpDoesNotExist},
			}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			front := &AgentClass{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "front"},
				Spec:       AgentClassSpec{SubagentSelector: &SubagentSelector{Selector: tc.selector}},
			}
			classes := []AgentClass{
				{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "labelled", Labels: labelled}},
				{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "never-labelled"}},
			}
			sel, err := front.Spec.SubagentSelector.Compile()
			roster, rosterErr := front.EffectiveRoster(classes)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, sel)
				require.ErrorIs(t, rosterErr, tc.wantErr, "an unusable selector contributes no roster")
				assert.Empty(t, roster)
				return
			}
			require.NoError(t, err)
			require.NoError(t, rosterErr)
			assert.Equal(t, []string{"labelled"}, roster, "a class that never carried a label is never matched")
		})
	}
}
