package artifactrender

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/authzed/openagentprimitives/pkg/platform/manifests"
)

const webhookName = "artifactrender.agentprimitives.authzed.com"

// TestShippedWebhookConfigEnforcesTheGate pins the admission wiring in the
// embedded install bundle. envtest registers no ValidatingWebhookConfiguration,
// so nothing else in any suite would notice this webhook being unhooked: a
// wrong path, failurePolicy Ignore, or a matchConditions expression that never
// matches a runner would all leave every suite green and the gate dead. See
// pkg/controllers/webhooks/subagentrequest/registration_test.go for why the
// SHIPPED bundle, not config/, is what is read.
func TestShippedWebhookConfigEnforcesTheGate(t *testing.T) {
	docs, err := manifests.Split(manifests.Install)
	require.NoError(t, err, "split the embedded install bundle")

	var hook *admissionregistrationv1.ValidatingWebhook
	for _, d := range docs {
		if d.GetKind() != "ValidatingWebhookConfiguration" {
			continue
		}
		var vwc admissionregistrationv1.ValidatingWebhookConfiguration
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(d.Object, &vwc), "decode %s", d.GetName())
		for i := range vwc.Webhooks {
			if vwc.Webhooks[i].Name == webhookName {
				hook = &vwc.Webhooks[i]
			}
		}
	}
	require.NotNil(t, hook, "install.yaml must ship the %s webhook", webhookName)

	require.NotNil(t, hook.FailurePolicy)
	assert.Equal(t, admissionregistrationv1.Fail, *hook.FailurePolicy,
		"Ignore would let anyone who can crash or outwait the webhook create a render the operator reads with its unrestricted store")
	require.NotNil(t, hook.ClientConfig.Service)
	require.NotNil(t, hook.ClientConfig.Service.Path)
	assert.Equal(t, Path, *hook.ClientConfig.Service.Path, "configured path must match the registered route")

	require.Len(t, hook.Rules, 1)
	assert.ElementsMatch(t, []string{"artifactrenders"}, hook.Rules[0].Resources)
	assert.Contains(t, hook.Rules[0].Operations, admissionregistrationv1.Create)

	require.Len(t, hook.MatchConditions, 1, "matchConditions bound failurePolicy: Fail to runner ServiceAccounts")
	env, err := cel.NewEnv(cel.Variable("request", cel.MapType(cel.StringType, types.DynType)))
	require.NoError(t, err)
	ast, iss := env.Compile(hook.MatchConditions[0].Expression)
	require.True(t, iss == nil || iss.Err() == nil, "compile matchConditions: %v", iss)
	prog, err := env.Program(ast)
	require.NoError(t, err)
	for username, want := range map[string]bool{
		runnerOf("default", "lead-1"):                                    true,
		"system:serviceaccount:agentprimitives-system:spicebox-operator": false,
		"system:serviceaccount:agentprimitives-system:spicebox-webd":     false,
		"kubernetes-admin": false,
	} {
		out, _, err := prog.Eval(map[string]any{"request": map[string]any{"userInfo": map[string]any{"username": username}}})
		require.NoError(t, err, "evaluate for %q", username)
		assert.Equal(t, want, out.Value(), "matchConditions for %q", username)
	}
}
