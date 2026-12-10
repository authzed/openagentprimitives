package admission

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// leaving is a replaced session's pod as the snapshot still counts it: bound
// to node, requesting cpu.
func leaving(node string, cpuMilli int64) PlacedPod {
	return PlacedPod{Node: node, PodDemand: PodDemand{CPUMilli: cpuMilli}}
}

// TestDecideHandover pins how a replacement takes over its predecessor's
// admission: ahead of the line, only when its whole set fits once the
// predecessor's leaving pods are counted as gone, and only when its line has a
// slot for it. A successor that does not inherit joins its line as an
// ordinary candidate, with the predecessor's pods still counted.
func TestDecideHandover(t *testing.T) {
	// One 2-CPU node. Each case says which pods already stand on it.
	node := testNode("a", "2", "1Gi", "10")
	cases := []struct {
		name             string
		standing         []corev1.Pod
		unknown          bool
		in               Input
		wantInherit      []types.NamespacedName
		wantNotInherited []types.NamespacedName
		wantAdmit        []types.NamespacedName
		wantPositions    map[string]int32
		wantCapBlocked   map[string]bool
	}{
		{
			name:     "full cluster, predecessor's pod still standing, an older newcomer waiting: the replacement inherits and the newcomer keeps waiting",
			standing: []corev1.Pod{testPod("a", "1"), testPod("a", "1000m")},
			in: Input{
				Waiting:   []Candidate{cand("newcomer", "ns/x", 0, false, 1000)},
				Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, false, 1000), Leaving: []PlacedPod{leaving("a", 1000)}}},
			},
			wantInherit:   keys("succ"),
			wantPositions: map[string]int32{"newcomer": 1},
		},
		{
			name:     "predecessor's pods already gone, one place free, an older newcomer waiting: the replacement takes the place, not the newcomer",
			standing: []corev1.Pod{testPod("a", "1")},
			in: Input{
				Waiting:   []Candidate{cand("newcomer", "ns/x", 0, false, 1000)},
				Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, false, 1000)}},
			},
			wantInherit:   keys("succ"),
			wantPositions: map[string]int32{"newcomer": 1},
		},
		{
			name:     "replacement needs more than its predecessor gives back: not inherited, queued in line order, and the predecessor's pod is still counted so nobody is admitted into it",
			standing: []corev1.Pod{testPod("a", "1"), testPod("a", "1000m")},
			in: Input{
				Waiting:   []Candidate{cand("newcomer", "ns/x", 0, false, 1000)},
				Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, false, 2000), Leaving: []PlacedPod{leaving("a", 1000)}}},
			},
			wantNotInherited: keys("succ"),
			wantPositions:    map[string]int32{"newcomer": 1, "succ": 2},
		},
		{
			name:     "delegated child replacement in a line at its cap: inherits, since a cap never blocks a child",
			standing: []corev1.Pod{testPod("a", "1")},
			in: Input{
				Caps:      map[string]int32{"ns/x": 1},
				Holders:   []Holder{holder("other", "ns/x", false, 1000)},
				Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, true, 1000)}},
			},
			wantInherit: keys("succ"),
		},
		{
			name:     "line already at its cap: the replacement does not inherit and waits on the cap",
			standing: []corev1.Pod{testPod("a", "1")},
			in: Input{
				Caps:      map[string]int32{"ns/x": 1},
				Holders:   []Holder{holder("other", "ns/x", false, 1000)},
				Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, false, 1000)}},
			},
			wantNotInherited: keys("succ"),
			wantPositions:    map[string]int32{"succ": 1},
			wantCapBlocked:   map[string]bool{"ns/x": true},
		},
		{
			name:     "two replacements, room for one once both predecessors' pods are counted: the older inherits, the other queues",
			standing: []corev1.Pod{testPod("a", "1"), testPod("a", "1000m")},
			in: Input{
				Handovers: []Handover{
					{Successor: cand("late", "ns/x", 9, false, 2000), Leaving: []PlacedPod{leaving("a", 1000)}},
					{Successor: cand("early", "ns/x", 1, false, 1000), Leaving: []PlacedPod{leaving("a", 1000)}},
				},
			},
			wantInherit:      keys("early"),
			wantNotInherited: keys("late"),
			wantPositions:    map[string]int32{"late": 1},
		},
		{
			name:    "capacity unknown: the replacement inherits, as everything is admitted without a fit check",
			unknown: true,
			in: Input{
				Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, false, 1000)}},
			},
			wantInherit: keys("succ"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if tc.unknown {
				in.Model = NewNodeModel(nil, nil)
			} else {
				in.Model = NewNodeModel([]corev1.Node{node}, tc.standing)
			}
			dec := Decide(in)
			assert.ElementsMatch(t, tc.wantInherit, dec.Inherit, "inherit")
			assert.ElementsMatch(t, tc.wantNotInherited, dec.NotInherited, "not inherited")
			assert.ElementsMatch(t, tc.wantAdmit, dec.Admit, "admitted through the line")
			got := map[string]int32{}
			for k, p := range dec.Positions {
				got[k.Name] = p.Index
			}
			want := tc.wantPositions
			if want == nil {
				want = map[string]int32{}
			}
			assert.Equal(t, want, got, "positions of everyone still waiting")
			wantCap := tc.wantCapBlocked
			if wantCap == nil {
				wantCap = map[string]bool{}
			}
			assert.Equal(t, wantCap, dec.CapBlocked, "cap-blocked lines")
		})
	}
}

// An inherited admission is reserved on the model the same pass, so the room
// cannot also go to the head of another line.
func TestDecideHandoverReservesInheritedRoom(t *testing.T) {
	node := testNode("a", "2", "1Gi", "10")
	in := Input{
		Model:     NewNodeModel([]corev1.Node{node}, []corev1.Pod{testPod("a", "1"), testPod("a", "1000m")}),
		Waiting:   []Candidate{cand("other-line", "ns/y", 0, false, 1000)},
		Handovers: []Handover{{Successor: cand("succ", "ns/x", 5, false, 1000), Leaving: []PlacedPod{leaving("a", 1000)}}},
	}
	dec := Decide(in)
	assert.Equal(t, keys("succ"), dec.Inherit)
	assert.Empty(t, dec.Admit, "the room the predecessor gives back is the successor's; nobody else is admitted into it")
	assert.False(t, in.Model.Reserve(Demand{Pods: []PodDemand{pod("probe", 1000)}}), "the model has no room left after the handover")
}
