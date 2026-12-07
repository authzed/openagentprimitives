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
