package agentclass

import (
	"context"
	"testing"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func invocationBundleObjects() (*api.SpiceboxClass, *api.SpiceboxToolspec, *api.SpiceboxToolkit) {
	cls := &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "experiment"}, Spec: api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Tools: []api.SpiceboxTool{{Name: "offline-report", Command: []string{"offline-report"}}}}}
	ts := &api.SpiceboxToolspec{ObjectMeta: metav1.ObjectMeta{Name: "offline-spec"}, Spec: api.SpiceboxToolspecSpec{Toolkit: api.ToolspecToolkitRef{Name: "offline-report", Revision: "fixture-v1"}, AllowSubcommands: []string{"run"}}, Status: api.SpiceboxToolspecStatus{Conditions: []metav1.Condition{{Type: api.SpiceboxToolspecConditionValid, Status: metav1.ConditionTrue}}}}
	tk := &api.SpiceboxToolkit{ObjectMeta: metav1.ObjectMeta{Name: "offline-report"}, Spec: api.SpiceboxToolkitSpec{Name: "offline-report", Version: "1", ToolkitRevision: "fixture-v1", Target: api.ToolkitTarget{Binary: "offline-report"}, Parser: api.ToolkitParserConfig{Kind: "declarative"}, Subcommands: []api.ToolkitSubcommand{{Path: []string{"run"}}}}}
	return cls, ts, tk
}
func invocationBundleClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(s))
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
}
func TestInvocationBundlesAllowOnlyCredentialFreeIdentitylessTools(t *testing.T) {
	for _, name := range []string{"identityless invocation", "plain environment", "declared credential effect", "explicit identity", "inherited identity", "credential remap", "sensitive toolkit", "unknown toolkit", "wrong revision", "session still requires identity"} {
		t.Run(name, func(t *testing.T) {
			cls, ts, tk := invocationBundleObjects()
			b := api.ToolBundle{Name: "experiment", Class: cls.Name, Toolspecs: []string{ts.Name}}
			defaultIdentity := ""
			objects := []client.Object{cls, ts, tk}
			switch name {
			case "explicit identity":
				b.AgentIdentity = "fetch"
			case "inherited identity":
				defaultIdentity = "fetch"
			case "credential remap":
				b.CredentialRemap = map[string]string{"credential": "other"}
			case "plain environment":
				tk.Spec.Env.Allowed = []api.ToolkitEnvVar{{Name: "FIXTURE_MODE"}}
				tk.Spec.EnvDefaults = map[string]string{"FIXTURE_MODE": "offline"}
			case "declared credential effect":
				tk.Spec.Subcommands[0].Effects.Creds.Required = []string{"token"}
			case "sensitive toolkit":
				tk.Spec.Env.Allowed = []api.ToolkitEnvVar{{Name: "TOKEN", Sensitive: true, Credential: "token"}}
			case "unknown toolkit":
				objects = objects[:2]
			case "wrong revision":
				ts.Spec.Toolkit.Revision = "wrong"
			case "session still requires identity":
				cls.Spec.ExecutionLifetime = api.SandboxLifetimeSession
			}
			_, reason, message := validateBundles(context.Background(), invocationBundleClient(t, objects...), "default", []api.ToolBundle{b}, defaultIdentity, "")
			if name == "identityless invocation" || name == "plain environment" {
				assert.Empty(t, reason, message)
			} else {
				assert.NotEmpty(t, reason, "unsafe bundle accepted: %s", name)
			}
		})
	}
}
func TestInvocationAndCredentialedSessionBundlesCanShareOneAgent(t *testing.T) {
	cls, ts, tk := invocationBundleObjects()
	pod := &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "fetch"}, Spec: api.SpiceboxClassSpec{Tools: []api.SpiceboxTool{{Name: "git", Command: []string{"git"}}}}}
	git := ts.DeepCopy()
	git.Name = "fetch-spec"
	git.Spec.Toolkit = api.ToolspecToolkitRef{Name: "git", Revision: "2026-04-24"}
	git.Spec.AllowSubcommands = []string{"clone"}
	identity := &api.AgentIdentity{ObjectMeta: metav1.ObjectMeta{Name: "fetch", Namespace: "default"}, Spec: api.AgentIdentitySpec{Credentials: []api.AgentCredential{{Name: "git-token"}}}, Status: api.AgentIdentityStatus{Conditions: []metav1.Condition{{Type: "Valid", Status: metav1.ConditionTrue}}}}
	c := invocationBundleClient(t, cls, ts, tk, pod, git, identity)
	_, reason, message := validateBundles(context.Background(), c, "default", []api.ToolBundle{{Name: "fetch", Class: pod.Name, Toolspecs: []string{git.Name}, AgentIdentity: identity.Name}, {Name: "experiment", Class: cls.Name, Toolspecs: []string{ts.Name}}}, "", "")
	assert.Empty(t, reason, message)
}
