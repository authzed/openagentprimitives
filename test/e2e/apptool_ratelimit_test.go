//go:build e2e

package e2e_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/test/e2e"
)

// A fixture's mcpUiAppTools.maxCallsPerMin must limit an MCPServer's app tools
// in the harness too, or a scenario can pass at a rate production refuses.
func TestInProcessFactory_MCPServerAppToolLimitReachesTheLoop(t *testing.T) {
	stub := e2e.NewMCPStub(t)
	stub.OnTool("refresh", func(map[string]any) any { return "fresh" })
	one := int32(1)
	server := &spiceboxv1alpha1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-server", Namespace: "default"},
		Spec: spiceboxv1alpha1.MCPServerSpec{
			Name:          "demo-server",
			Server:        spiceboxv1alpha1.MCPServerServer{URL: stub.URL(), Transport: "streamable-http"},
			MCPUIAppTools: &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true, MaxCallsPerMin: &one},
			Tools: []spiceboxv1alpha1.MCPServerTool{{
				Name: "refresh", Visibility: []string{"app"},
				Permission: &authz.Permission{StateImpact: authz.Readonly},
			}},
		},
		Status: spiceboxv1alpha1.MCPServerStatus{Conditions: []metav1.Condition{{
			Type: spiceboxv1alpha1.MCPServerConditionValid, Status: metav1.ConditionTrue,
		}}},
	}
	class := &spiceboxv1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-agent", Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentClassSpec{
			Model: &spiceboxv1alpha1.ModelConfig{
				Provider: "test", Name: "scripted",
				APIKey: spiceboxv1alpha1.SecretKeyRef{Name: "placeholder", Key: "api-key"},
			},
			SystemPrompt: spiceboxv1alpha1.PromptSource{Inline: "you are a test agent"},
			// The reference's name differs from the server's: the limit is kept
			// under the server's own name, as the tools' origin is.
			MCPServers: []spiceboxv1alpha1.AgentClassMCPServerRef{{Name: "demo", Ref: "demo-server"}},
		},
	}
	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-limit", Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			Class:  "demo-agent",
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "hello"},
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	f := &e2e.InProcessRunnerFactory{
		LLM: e2e.NewScriptedLLM(t),
		K8s: fake.NewClientBuilder().WithScheme(scheme).WithObjects(server, class, sess).Build(),
	}

	lim, err := f.BuildLoopAppToolRateLimiterForTest(sess, class)
	require.NoError(t, err, "buildLoop")
	assert.True(t, lim.Allow("mcpserver/demo-server"), "the first call is within the limit")
	assert.False(t, lim.Allow("mcpserver/demo-server"), "the second call in the same minute is over it")
}
