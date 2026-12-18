package agentsession

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// TestWatchedObjectRequests_BrowserToolboxMapsToSessionsOfReferencingClasses
// pins that a BrowserToolbox edit re-enqueues exactly the sessions whose class
// references it, so a spec.access change reaches the gate's policy of a
// running session without waiting for an unrelated event.
func TestWatchedObjectRequests_BrowserToolboxMapsToSessionsOfReferencingClasses(t *testing.T) {
	const ns = "default"
	tb := &spiceboxv1alpha1.BrowserToolbox{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-tb"}}
	classWith := func(ns, name string, refs ...string) *spiceboxv1alpha1.AgentClass {
		ac := &spiceboxv1alpha1.AgentClass{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		for _, ref := range refs {
			ac.Spec.BrowserToolboxes = append(ac.Spec.BrowserToolboxes,
				spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: ref})
		}
		return ac
	}

	c := fake.NewClientBuilder().
		WithScheme(watchScheme(t)).
		WithObjects(
			classWith(ns, "uses-tb", "other-tb", "web-tb"),
			classWith(ns, "other-tb-only", "other-tb"),
			classWith(ns, "no-browsers"),
			// Same toolbox name in another namespace: refs resolve in the
			// session's own namespace, so this class is unrelated.
			classWith("other-ns", "uses-tb", "web-tb"),
			classSession(t, ns, "running", "uses-tb", spiceboxv1alpha1.AgentSessionPhaseRunning),
			classSession(t, ns, "finished", "uses-tb", spiceboxv1alpha1.AgentSessionPhaseSucceeded),
			classSession(t, ns, "other-tb-session", "other-tb-only", spiceboxv1alpha1.AgentSessionPhaseRunning),
			classSession(t, ns, "no-browser-session", "no-browsers", spiceboxv1alpha1.AgentSessionPhaseRunning),
			classSession(t, "other-ns", "other-ns-session", "uses-tb", spiceboxv1alpha1.AgentSessionPhaseRunning),
		).
		Build()

	r := &Reconciler{Client: c}
	var names []string
	for _, req := range r.watchedObjectRequests(context.Background(), tb) {
		names = append(names, req.Namespace+"/"+req.Name)
	}
	assert.ElementsMatch(t, []string{"default/running", "default/finished"}, names,
		"only sessions whose class references the edited toolbox, in its namespace, are re-enqueued")
}
