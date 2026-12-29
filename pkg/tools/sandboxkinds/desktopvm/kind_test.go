package desktopvm

import (
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"testing"
)

func validClass() api.SpiceboxClassSpec {
	return api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Image: "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3", Resources: api.SpiceboxResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("3Gi"), EphemeralStorage: resource.MustParse("12Gi"), PidsLimit: 64}, Network: api.SpiceboxNetwork{Mode: "none"}}
}
func TestDesktopKindValidation(t *testing.T) {
	k := Kind{}
	require.NoError(t, k.ValidateClass(validClass()))
	require.True(t, k.Supports(sandboxkinds.FeatureInvocationLifetime))
	require.Empty(t, k.WorkspaceDomain())
	for _, tc := range []struct {
		name   string
		mutate func(*api.SpiceboxClassSpec)
	}{
		{"session", func(s *api.SpiceboxClassSpec) { s.ExecutionLifetime = api.SandboxLifetimeSession }},
		{"host path", func(s *api.SpiceboxClassSpec) { s.Image = "/tmp/disk" }},
		{"network", func(s *api.SpiceboxClassSpec) { s.Network.Mode = "allowlist" }},
		{"custom pid limit", func(s *api.SpiceboxClassSpec) { s.Resources.PidsLimit = 65 }},
		{"fractional cpu rounded up", func(s *api.SpiceboxClassSpec) { s.Resources.CPU = resource.MustParse("1.9999") }},
		{"cpu", func(s *api.SpiceboxClassSpec) { s.Resources.CPU = resource.MustParse("1") }},
		{"memory", func(s *api.SpiceboxClassSpec) { s.Resources.Memory = resource.MustParse("4Gi") }},
		{"disk", func(s *api.SpiceboxClassSpec) { s.Resources.EphemeralStorage = resource.MustParse("13Gi") }},
		{"scratch", func(s *api.SpiceboxClassSpec) { q := resource.MustParse("1Gi"); s.Resources.TmpSize = &q }},
		{"runtimeclass", func(s *api.SpiceboxClassSpec) { v := "kata"; s.RuntimeClassName = &v }},
		{"toolchain", func(s *api.SpiceboxClassSpec) { s.Toolchains = []string{"anything"} }},
	} {
		t.Run(tc.name, func(t *testing.T) { s := validClass(); tc.mutate(&s); require.Error(t, k.ValidateClass(s)) })
	}
	_, err := k.NewRuntime(sandboxkinds.Deps{})
	require.ErrorContains(t, err, "unavailable")
}
