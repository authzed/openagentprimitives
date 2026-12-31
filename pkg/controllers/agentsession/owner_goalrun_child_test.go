package agentsession

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// A goal run's delegated child has no starter and no goal of its own. It is
// owned by the run's goal managers, so the approvals it asks for reach the
// people who approved the run, and the run's members take part.
func TestResolveAndWriteOwners_GoalRunChild(t *testing.T) {
	const manage = "agent_goal:goal-1#manage"
	const members = "group:g1#member"
	sch := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(sch))

	run := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "goal-run"},
		Spec:       spiceboxv1alpha1.AgentSessionSpec{GoalExecution: &spiceboxv1alpha1.GoalExecutionReference{OccurrenceID: "occ"}},
	}
	plain := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "plain"}}
	child := func(parent string) *spiceboxv1alpha1.AgentSession {
		return &spiceboxv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: parent + "-child"},
			Spec:       spiceboxv1alpha1.AgentSessionSpec{Parent: &spiceboxv1alpha1.NamespacedRef{Namespace: "team", Name: parent}},
		}
	}
	c := fakeclient.NewClientBuilder().WithScheme(sch).WithObjects(run, plain).Build()
	ac := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{IdentityMode: "agent"}}

	t.Run("child of a goal run: owned by the goal's managers, its members participate", func(t *testing.T) {
		g := &goalOwnerGranter{}
		r := &Reconciler{Client: c, AuthzGranter: g,
			GoalValidator: goalOwnersValidator{owners: GoalRunOwners{Owner: manage, Participant: members}}}
		require.NoError(t, r.ResolveAndWriteOwners(context.Background(), child("goal-run"), nil, ac))
		assert.Equal(t, []string{manage}, g.owners)
		assert.Equal(t, []string{members}, g.participants)
	})
	t.Run("control: a child of an ordinary session with no starter still has no owner", func(t *testing.T) {
		g := &goalOwnerGranter{}
		r := &Reconciler{Client: c, AuthzGranter: g,
			GoalValidator: goalOwnersValidator{owners: GoalRunOwners{Owner: manage, Participant: members}}}
		require.Error(t, r.ResolveAndWriteOwners(context.Background(), child("plain"), nil, ac))
		assert.Empty(t, g.owners)
	})
	t.Run("a starterless child whose parent is missing, not marked as a goal run's: the channel owner is written", func(t *testing.T) {
		g := &goalOwnerGranter{}
		r := &Reconciler{Client: c, AuthzGranter: g,
			GoalValidator: goalOwnersValidator{owners: GoalRunOwners{Owner: manage, Participant: members}}}
		ch := &spiceboxv1alpha1.Channel{Spec: spiceboxv1alpha1.ChannelSpec{Owner: &spiceboxv1alpha1.ChannelOwnerPolicy{Explicit: "user:cron-owner"}}}
		require.NoError(t, r.ResolveAndWriteOwners(context.Background(), child("gone"), ch, ac))
		assert.Equal(t, []string{"user:cron-owner"}, g.owners)
	})
	t.Run("a goal run's marked child whose run cannot be read: fails closed, no owner written", func(t *testing.T) {
		g := &goalOwnerGranter{}
		r := &Reconciler{Client: c, AuthzGranter: g,
			GoalValidator: goalOwnersValidator{owners: GoalRunOwners{Owner: manage, Participant: members}}}
		ch := &spiceboxv1alpha1.Channel{Spec: spiceboxv1alpha1.ChannelSpec{Owner: &spiceboxv1alpha1.ChannelOwnerPolicy{Explicit: "user:cron-owner"}}}
		marked := child("gone")
		marked.Annotations = map[string]string{spiceboxv1alpha1.AnnotationGoalRunChild: "gone"}
		require.Error(t, r.ResolveAndWriteOwners(context.Background(), marked, ch, ac))
		assert.Empty(t, g.owners)
	})
}
