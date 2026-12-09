package subagentrequest

// Delegation through spec.subagentSelector: a class the parent never names
// becomes a roster member because its labels match, and every check a named
// member goes through — mode ceiling, digest-pin requirement, graph — answers
// for it from the live child, not from the parent's published status.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// delegableSelector selects classes carrying the conventional delegable label.
func delegableSelector(modes ...string) *v1.SubagentSelector {
	return &v1.SubagentSelector{
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{v1.LabelDelegable: "true"}},
		Modes:    modes,
	}
}

// frontDoor is a parent class that reaches its children through a selector,
// with an optional named roster beside it.
func frontDoor(t *testing.T, name string, sel *v1.SubagentSelector, roster ...string) *v1.AgentClass {
	t.Helper()
	pc := parentClass(t, name, roster...)
	pc.Spec.SubagentSelector = sel
	return pc
}

// naming gives a class a named roster of its own.
func naming(ac *v1.AgentClass, names ...string) *v1.AgentClass {
	ac.Spec.Subagents = names
	return ac
}

// delegable labels a class into every delegableSelector.
func delegable(ac *v1.AgentClass) *v1.AgentClass {
	ac.Labels = map[string]string{v1.LabelDelegable: "true"}
	return ac
}

func TestReconcile_SubagentSelector(t *testing.T) {
	cases := []struct {
		name       string
		objs       func(t *testing.T) []client.Object
		class      string
		mode       string
		wantPhase  string
		wantReason string
		wantDeterm string
	}{
		{
			name: "labelled class, single_turn: Running without being named",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{frontDoor(t, "demo-front", delegableSelector()), delegable(childClass(t, "demo-coder"))}
			},
			class: "demo-coder", wantPhase: v1.SubagentRequestPhaseRunning,
		},
		{
			name: "unlabelled class: Denied/OffRoster naming the selector",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{frontDoor(t, "demo-front", delegableSelector()), childClass(t, "demo-coder")}
			},
			class: "demo-coder", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "OffRoster", wantDeterm: "subagent selector",
		},
		{
			name: "selector modes permit task: Running",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{frontDoor(t, "demo-front", delegableSelector(v1.SubagentModeTask)), delegable(childClass(t, "demo-coder"))}
			},
			class: "demo-coder", mode: v1.SubagentModeTask, wantPhase: v1.SubagentRequestPhaseRunning,
		},
		{
			name: "selector modes permit task only, chat asked: Denied/SubagentModeNotPermitted",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{frontDoor(t, "demo-front", delegableSelector(v1.SubagentModeTask)), delegable(childClass(t, "demo-coder"))}
			},
			class: "demo-coder", mode: v1.SubagentModeChat, wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "SubagentModeNotPermitted",
		},
		{
			name: "named with task, selected with chat: chat permitted by the union",
			objs: func(t *testing.T) []client.Object {
				pc := frontDoor(t, "demo-front", delegableSelector(v1.SubagentModeChat), "demo-coder")
				pc.Spec.SubagentModes = map[string][]string{"demo-coder": {v1.SubagentModeTask}}
				return []client.Object{pc, delegable(childClass(t, "demo-coder"))}
			},
			class: "demo-coder", mode: v1.SubagentModeChat, wantPhase: v1.SubagentRequestPhaseRunning,
		},
		{
			name: "front door labelled with its own selector, asking itself: Denied/OffRoster",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{delegable(frontDoor(t, "demo-front", delegableSelector()))}
			},
			class: "demo-front", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "OffRoster",
		},
		{
			name: "pins required, selector-only member: Denied/DigestPinRequired naming the selector",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{
					clusterSettingsRequiringDigestPins(t, true),
					frontDoor(t, "demo-front", delegableSelector()), delegable(childClass(t, "demo-coder")),
				}
			},
			class: "demo-coder", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "DigestPinRequired", wantDeterm: "subagentSelector",
		},
		{
			name: "two front doors selecting each other: Denied/RosterInvalid as a cycle",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{
					delegable(frontDoor(t, "demo-front", delegableSelector())),
					delegable(frontDoor(t, "demo-other", delegableSelector())),
				}
			},
			class: "demo-other", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: v1.ReasonRosterInvalid, wantDeterm: "cycle",
		},
		{
			// Fail closed for the whole front door: the request names the
			// healthy member, and it is still refused, because another selected
			// member's own roster makes the graph invalid.
			name: "another selected member names a missing class: healthy member Denied/RosterInvalid naming the path",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{
					frontDoor(t, "demo-front", delegableSelector()),
					naming(delegable(childClass(t, "demo-coder")), "demo-ghost"),
					delegable(childClass(t, "demo-writer")),
				}
			},
			class: "demo-writer", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: v1.ReasonRosterInvalid,
			wantDeterm: `subagent "demo-ghost" is not an AgentClass in this namespace (delegation path [demo-front demo-coder demo-ghost])`,
		},
		{
			name: "another selected member's chain is too deep: healthy member Denied/RosterInvalid naming the path",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{
					frontDoor(t, "demo-front", delegableSelector()),
					naming(delegable(childClass(t, "demo-coder")), "demo-level2"),
					naming(childClass(t, "demo-level2"), "demo-level3"),
					naming(childClass(t, "demo-level3"), "demo-level4"),
					childClass(t, "demo-level4"),
					delegable(childClass(t, "demo-writer")),
				}
			},
			class: "demo-writer", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: v1.ReasonRosterInvalid,
			wantDeterm: "delegation path [demo-front demo-coder demo-level2 demo-level3 demo-level4] exceeds the maximum delegation depth of 3",
		},
		{
			name: "selector with only an exclusion on the parent: Denied/RosterInvalid, an unlabelled class is not reached",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{
					frontDoor(t, "demo-front", &v1.SubagentSelector{Selector: metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "retired", Operator: metav1.LabelSelectorOpDoesNotExist}},
					}}),
					childClass(t, "demo-coder"),
				}
			},
			class: "demo-coder", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: v1.ReasonRosterInvalid, wantDeterm: "only excludes",
		},
		{
			name: "unusable selector on the parent: Denied/RosterInvalid",
			objs: func(t *testing.T) []client.Object {
				return []client.Object{
					frontDoor(t, "demo-front", &v1.SubagentSelector{}), delegable(childClass(t, "demo-coder")),
				}
			},
			class: "demo-coder", wantPhase: v1.SubagentRequestPhaseDenied, wantReason: v1.ReasonRosterInvalid, wantDeterm: "empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := append(tc.objs(t),
				parentSession(t, "demo-parent", "demo-front"),
				requestWithMode(t, "req-sel", "demo-parent", tc.class, tc.mode),
			)
			r, c := newReconciler(t, objs...)

			reconcileOnce(t, r, "req-sel")

			var got v1.SubagentRequest
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-sel"}, &got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason)
			if tc.wantDeterm != "" {
				assert.Contains(t, got.Status.Determination, tc.wantDeterm)
			}
			if tc.wantPhase == v1.SubagentRequestPhaseDenied {
				assert.Nil(t, got.Status.ChildRef, "a denied delegation must not name a child")
			} else {
				assert.NotNil(t, got.Status.ChildRef, "an admitted delegation creates its child")
			}
		})
	}
}
