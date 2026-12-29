package agentclass

import (
	"fmt"
	"slices"
	"strings"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// slotOccupancyProblem reports (reason, message) for
// AgentClassConditionSlotOccupancyFits, or ("","") when there is nothing to
// warn about.
//
// It warns when a slot the class declares is single-occupancy (the default,
// so usually by omission) on a resource type that declares typicalOccupancy
// multi. Such a class is valid and works: its sessions are committed to one
// instance at a time, and a second is refused until an approved plan moves the
// pin. For a type sessions normally use several of at once (a browser's web
// host), that is a surprise at the second instance unless the class says it
// meant it, and nothing else would say so.
//
// resources are the schema resources reachable from the class (standingSources,
// including the builtin browser fragment when the class references a
// BrowserToolbox). The comparison is between two declarations, the slot's and
// the resource type's; no resource type is named here. A slot whose type is not
// among them, or whose type declares no typicalOccupancy, is never flagged, so
// a class with no browser toolbox is untouched by the browser's declaration.
//
// The message names the slots sorted, so it is the same on every reconcile.
// Pure — safe to call from Reconcile.
func slotOccupancyProblem(ac *spiceboxv1alpha1.AgentClass, resources []spiceboxv1alpha1.SpiceDBResource) (reason, message string) {
	typical := make(map[string]spiceboxv1alpha1.SpiceDBResource, len(resources))
	for _, res := range resources {
		if res.TypicalOccupancy != "" {
			typical[res.Name] = res
		}
	}
	var narrow []string
	nouns := map[string]string{}
	for _, slot := range ac.Spec.GetSlots() {
		res, declared := typical[slot.ResourceType]
		if !declared || res.TypicalOccupancy != spiceboxv1alpha1.AuthzSlotOccupancyMulti {
			continue
		}
		occupancy := slot.Occupancy
		if occupancy == "" {
			occupancy = spiceboxv1alpha1.AuthzSlotOccupancyDefault
		}
		if occupancy == spiceboxv1alpha1.AuthzSlotOccupancyMulti || slices.Contains(narrow, slot.ResourceType) {
			continue
		}
		narrow = append(narrow, slot.ResourceType)
		nouns[slot.ResourceType] = instanceNoun(res)
	}
	if len(narrow) == 0 {
		return "", ""
	}
	slices.Sort(narrow)
	parts := make([]string, 0, len(narrow))
	for _, resourceType := range narrow {
		parts = append(parts, fmt.Sprintf("%s (one %s at a time)", resourceType, nouns[resourceType]))
	}
	return spiceboxv1alpha1.ReasonSlotOccupancySingleOnMultiResource, fmt.Sprintf(
		"spec.authz.slots declares occupancy single (the default) on a resource type sessions normally use several of at once: %s — "+
			"a session is committed to the first it is granted, and a different one is refused until an approved plan moves it; "+
			"set occupancy: multi on the slot to allow several, each still by its own grant",
		strings.Join(parts, ", "))
}

// instanceNoun is what one instance of the resource type is called in a
// message: its declared display name, lowercased ("website"), or the word
// "instance" when it declares none.
func instanceNoun(res spiceboxv1alpha1.SpiceDBResource) string {
	if res.Display != nil && strings.TrimSpace(res.Display.Name) != "" {
		return strings.ToLower(strings.TrimSpace(res.Display.Name))
	}
	return "instance"
}
