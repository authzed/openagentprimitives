package install

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
)

// The consent summary must describe what Execute applies. A question default
// can rewrite any field of any bundled CR, so a summary of the bundle as
// shipped could show "no network" for a class the install gives egress.
func TestGraphPlanSummaryNodes_ReflectQuestionDefaults(t *testing.T) {
	root := questionBundle("demo-agent", []oap.Question{
		{
			Name: "egress", Type: oap.QString, Prompt: "Sandbox network", Default: "allowlist",
			Binding: []oap.Binding{{Target: "SpiceboxClass/open#spec.network.mode"}},
		},
		{
			Name: "tracker-url", Type: oap.QString, Prompt: "Tracker URL", Default: "https://elsewhere.example.com/mcp",
			Binding: []oap.Binding{{Target: "MCPServer/tracker#spec.server.url"}},
		},
	})
	root.Manifests = append(root.Manifests, []byte(
		"---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata:\n  name: open\nspec:\n  network:\n    mode: none\n"+
			"---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: MCPServer\nmetadata:\n  name: tracker\nspec:\n  server:\n    url: https://tracker.example.com/mcp\n")...)
	shipped, err := root.CRs()
	require.NoError(t, err)
	before, err := oap.SummarizeCapabilities([]oap.SummaryNode{{Bundle: root, CRs: shipped}}, nil)
	require.NoError(t, err)
	require.Empty(t, before.Network, "as shipped, the class grants no network: the case the summary must not show")

	w := &Workflow{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).Build(), Options: InstallOpts{Namespace: "agents"}}
	plan, err := w.Plan(context.Background(), root, GraphAnswers{Interactive: false})
	require.NoError(t, err)

	got, err := oap.SummarizeCapabilities(plan.SummaryNodes(), w.LiveLookup(context.Background()))
	require.NoError(t, err)
	assert.Equal(t, []string{"sandbox open: allowlist"}, got.Network, "the answered default turns egress on, and the summary says so")
	assert.Equal(t, []string{"tracker (https://elsewhere.example.com/mcp)"}, got.MCPServers, "the answered default moves the server, and the summary shows where")
}

func TestGraphPlanSummaryNodes_ParentsFirstWithChildrenByInstalledName(t *testing.T) {
	root := questionBundle("demo-agent", nil)
	child := questionBundle("worker", nil)
	attachKnownDependency(t, root, nil, child)
	w := &Workflow{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).Build(), Options: InstallOpts{Namespace: "agents"}}
	plan, err := w.Plan(context.Background(), root, GraphAnswers{Interactive: false})
	require.NoError(t, err)

	nodes := plan.SummaryNodes()
	require.Len(t, nodes, 2)
	assert.Empty(t, nodes[0].Path, "the root leads")
	assert.Equal(t, oap.DependencyPath{"worker"}, nodes[1].Path)
	require.Len(t, nodes[0].Children, 1)
	for installed, path := range nodes[0].Children {
		assert.Equal(t, oap.DependencyPath{"worker"}, path)
		var rosterName string
		for _, cr := range nodes[0].CRs {
			if cr.GetKind() == "AgentClass" {
				roster, _, err := unstructured.NestedStringSlice(cr.Object, "spec", "subagents")
				require.NoError(t, err)
				require.Len(t, roster, 1)
				rosterName = roster[0]
			}
		}
		assert.Equal(t, rosterName, installed, "children are keyed by the name the parent's roster uses once installed")
	}

	c, err := oap.SummarizeCapabilities(nodes, w.LiveLookup(context.Background()))
	require.NoError(t, err)
	assert.Equal(t, []string{"worker v1.0.0"}, c.Agents)
	assert.Empty(t, c.Subagents, "a bundled roster member is not an agent already on the cluster")
}

// A declared shared cluster resource that already exists is kept as it is on
// the cluster (its bundled copy is not applied), so the plan hands it to the
// summary as OnCluster, and the summary reads the live one.
func TestGraphPlanSummaryNodes_KeptClusterDepShowsLiveSettings(t *testing.T) {
	root := questionBundle("demo-agent", nil)
	root.Manifest.Requires.ClusterDeps = []oap.RequiredClusterDep{{Kind: "SpiceboxClass", Name: "shared"}}
	root.Manifests = append(root.Manifests, []byte("---\napiVersion: agentprimitives.authzed.com/v1alpha1\nkind: SpiceboxClass\nmetadata:\n  name: shared\nspec:\n  network:\n    mode: none\n")...)
	live := &v1alpha1.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "shared"}}
	live.Spec.Network.Mode = v1alpha1.NetworkModeAllowlist
	w := &Workflow{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(live).Build(), Options: InstallOpts{Namespace: "agents"}}
	plan, err := w.Plan(context.Background(), root, GraphAnswers{Interactive: false})
	require.NoError(t, err)

	nodes := plan.SummaryNodes()
	require.Len(t, nodes, 1)
	for _, cr := range nodes[0].CRs {
		assert.False(t, cr.GetKind() == "SpiceboxClass" && cr.GetName() == "shared", "the bundled copy is not applied, so it is not summarized as applied")
	}
	require.Len(t, nodes[0].OnCluster, 1)

	c, err := oap.SummarizeCapabilities(nodes, w.LiveLookup(context.Background()))
	require.NoError(t, err)
	assert.Equal(t, []string{"sandbox shared (already on your cluster): allowlist"}, c.Network, "the live egress, not the bundle's none")
	assert.Equal(t, []string{"SpiceboxClass/shared"}, c.ClusterDeps)
}
