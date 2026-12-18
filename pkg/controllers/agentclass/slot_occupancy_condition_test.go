package agentclass

import (
	"testing"

	"github.com/stretchr/testify/assert"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/tools/browserschema"
)

// occupancyClass is a class declaring one slot of resourceType with the given
// occupancy ("" leaves it to the default), optionally referencing a browser
// toolbox.
func occupancyClass(resourceType, occupancy string, browser bool) *spiceboxv1alpha1.AgentClass {
	ac := &spiceboxv1alpha1.AgentClass{
		Spec: spiceboxv1alpha1.AgentClassSpec{Authz: &spiceboxv1alpha1.AuthzBlock{
			Slots: []spiceboxv1alpha1.AuthzSlot{{ResourceType: resourceType, Permission: "act", Occupancy: occupancy}},
		}},
	}
	if browser {
		ac.Spec.BrowserToolboxes = []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: "web"}}
	}
	return ac
}

// classResources is what the reconciler hands slotOccupancyProblem for ac: the
// schema resources reachable from the class, which include the builtin browser
// fragment exactly when the class references a BrowserToolbox.
func classResources(ac *spiceboxv1alpha1.AgentClass, extra ...spiceboxv1alpha1.SpiceDBResource) []spiceboxv1alpha1.SpiceDBResource {
	out := standingSources(nil, browserSchemaToolkits(ac), nil)
	return append(out, extra...)
}

func TestSlotOccupancyProblem(t *testing.T) {
	multiResource := spiceboxv1alpha1.SpiceDBResource{Name: "demo_doc", TypicalOccupancy: "multi"}
	singleResource := spiceboxv1alpha1.SpiceDBResource{Name: "demo_review", TypicalOccupancy: "single"}
	silentResource := spiceboxv1alpha1.SpiceDBResource{Name: "demo_repo"}

	cases := []struct {
		name        string
		class       *spiceboxv1alpha1.AgentClass
		extra       []spiceboxv1alpha1.SpiceDBResource
		wantReason  string
		wantMessage []string
	}{
		{
			name:       "browser class, web host slot left at the default (single): warned, with how to change it",
			class:      occupancyClass(browserschema.WebHostType, "", true),
			wantReason: spiceboxv1alpha1.ReasonSlotOccupancySingleOnMultiResource,
			wantMessage: []string{
				"web_host (one website at a time)",
				"set occupancy: multi on the slot",
				"each still by its own grant",
			},
		},
		{
			name:       "browser class, web host slot explicitly single: warned the same way",
			class:      occupancyClass(browserschema.WebHostType, "single", true),
			wantReason: spiceboxv1alpha1.ReasonSlotOccupancySingleOnMultiResource,
		},
		{
			name:  "browser class, web host slot multi: nothing to warn about",
			class: occupancyClass(browserschema.WebHostType, "multi", true),
		},
		{
			name:  "no browser toolbox: the browser's declaration is not in reach and nothing is flagged",
			class: occupancyClass(browserschema.WebHostType, "", false),
		},
		{
			name:  "no slots at all: nothing to warn about",
			class: &spiceboxv1alpha1.AgentClass{},
		},
		{
			name:       "the rule is the resource type's declaration, not one type: another multi type is flagged too",
			class:      occupancyClass("demo_doc", "", false),
			extra:      []spiceboxv1alpha1.SpiceDBResource{multiResource},
			wantReason: spiceboxv1alpha1.ReasonSlotOccupancySingleOnMultiResource,
			wantMessage: []string{
				"demo_doc (one instance at a time)",
			},
		},
		{
			name:  "a type that declares itself single: a single slot fits",
			class: occupancyClass("demo_review", "", false),
			extra: []spiceboxv1alpha1.SpiceDBResource{singleResource},
		},
		{
			name:  "a type that declares nothing: never flagged",
			class: occupancyClass("demo_repo", "", false),
			extra: []spiceboxv1alpha1.SpiceDBResource{silentResource},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, message := slotOccupancyProblem(tc.class, classResources(tc.class, tc.extra...))
			assert.Equal(t, tc.wantReason, reason)
			if tc.wantReason == "" {
				assert.Empty(t, message)
			}
			for _, want := range tc.wantMessage {
				assert.Contains(t, message, want)
			}
		})
	}
}

// The message must not change between reconciles of an unchanged class, or the
// condition would be rewritten every pass: slots are named in sorted order
// whatever order the class lists them in.
func TestSlotOccupancyProblem_MessageIsStable(t *testing.T) {
	resources := []spiceboxv1alpha1.SpiceDBResource{
		{Name: "demo_b", TypicalOccupancy: "multi"},
		{Name: "demo_a", TypicalOccupancy: "multi"},
	}
	class := func(order ...string) *spiceboxv1alpha1.AgentClass {
		ac := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{Authz: &spiceboxv1alpha1.AuthzBlock{}}}
		for _, rt := range order {
			ac.Spec.Authz.Slots = append(ac.Spec.Authz.Slots, spiceboxv1alpha1.AuthzSlot{ResourceType: rt, Permission: "act"})
		}
		return ac
	}
	_, first := slotOccupancyProblem(class("demo_b", "demo_a"), resources)
	_, second := slotOccupancyProblem(class("demo_a", "demo_b"), resources)
	assert.Equal(t, first, second)
	assert.Contains(t, first, "demo_a (one instance at a time), demo_b (one instance at a time)")
}
