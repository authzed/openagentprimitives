package v1alpha1_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	. "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// bundlesNaming returns one ToolBundle per identity name; an empty name is a
// bundle that inherits the class's identity.
func bundlesNaming(identities ...string) []ToolBundle {
	out := make([]ToolBundle, 0, len(identities))
	for _, id := range identities {
		out = append(out, ToolBundle{Name: "b", Class: "sandbox-class", AgentIdentity: id})
	}
	return out
}

func TestBundleAgentIdentity(t *testing.T) {
	cases := []struct {
		name          string
		classIdentity string
		bundle        string
		want          string
	}{
		{name: "bundle names its own, class names another: the bundle's wins", classIdentity: "class-id", bundle: "bundle-id", want: "bundle-id"},
		{name: "bundle names its own, class names none: the bundle's", bundle: "bundle-id", want: "bundle-id"},
		{name: "bundle names none: the class's", classIdentity: "class-id", want: "class-id"},
		{name: "neither names one: empty", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &AgentClassSpec{AgentIdentity: tc.classIdentity}
			assert.Equal(t, tc.want, spec.BundleAgentIdentity(ToolBundle{AgentIdentity: tc.bundle}))
		})
	}

	t.Run("nil spec: the bundle's own name, without a panic", func(t *testing.T) {
		var spec *AgentClassSpec
		assert.Equal(t, "bundle-id", spec.BundleAgentIdentity(ToolBundle{AgentIdentity: "bundle-id"}))
		assert.Empty(t, spec.BundleAgentIdentity(ToolBundle{}))
	})
}

func TestBundleAgentIdentityOverrides(t *testing.T) {
	cases := []struct {
		name string
		spec *AgentClassSpec
		want []string
	}{
		{name: "nil spec: none", spec: nil, want: nil},
		{name: "no bundles: none", spec: &AgentClassSpec{AgentIdentity: "class-id"}, want: nil},
		{
			name: "bundles that inherit the class identity: none, the class's own name is not an override",
			spec: &AgentClassSpec{AgentIdentity: "class-id", ToolBundles: bundlesNaming("", "")},
			want: nil,
		},
		{
			name: "several bundles, repeated and unordered: each name once, sorted",
			spec: &AgentClassSpec{ToolBundles: bundlesNaming("zeta-id", "", "alpha-id", "zeta-id")},
			want: []string{"alpha-id", "zeta-id"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.spec.BundleAgentIdentityOverrides())
		})
	}

	t.Run("bundle order does not change the result", func(t *testing.T) {
		a := &AgentClassSpec{ToolBundles: bundlesNaming("one-id", "two-id", "three-id")}
		b := &AgentClassSpec{ToolBundles: bundlesNaming("three-id", "one-id", "two-id")}
		assert.Equal(t, a.BundleAgentIdentityOverrides(), b.BundleAgentIdentityOverrides())
	})
}
