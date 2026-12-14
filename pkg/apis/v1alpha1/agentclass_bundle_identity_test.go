package v1alpha1_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	. "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// bundlesNaming returns one ToolBundle per identity name; an empty name is a
// bundle that inherits the session's or the class's identity.
func bundlesNaming(identities ...string) []ToolBundle {
	out := make([]ToolBundle, 0, len(identities))
	for _, id := range identities {
		out = append(out, ToolBundle{Name: "b", Class: "sandbox-class", AgentIdentity: id})
	}
	return out
}

// sessionNaming is an AgentSession whose spec.agentIdentity is name (empty:
// the session names none).
func sessionNaming(name string) *AgentSession {
	return &AgentSession{Spec: AgentSessionSpec{AgentIdentity: name}}
}

// TestAgentIdentityOverrideRule pins the one precedence every reader and grant
// derives from: a bundle's own identity, else the session's, else the class's.
func TestAgentIdentityOverrideRule(t *testing.T) {
	cases := []struct {
		name            string
		classIdentity   string
		sessionIdentity string
		bundle          string
		wantBundle      string
		wantSession     string
	}{
		{name: "all three name one: the bundle's wins for the bundle, the session's for the session", classIdentity: "class-id", sessionIdentity: "session-id", bundle: "bundle-id", wantBundle: "bundle-id", wantSession: "session-id"},
		{name: "bundle names its own, class names another: the bundle's wins", classIdentity: "class-id", bundle: "bundle-id", wantBundle: "bundle-id", wantSession: "class-id"},
		{name: "bundle names none, session overrides the class: the session's wins", classIdentity: "class-id", sessionIdentity: "session-id", wantBundle: "session-id", wantSession: "session-id"},
		{name: "only the class names one: the class's", classIdentity: "class-id", wantBundle: "class-id", wantSession: "class-id"},
		{name: "only the session names one: the session's", sessionIdentity: "session-id", wantBundle: "session-id", wantSession: "session-id"},
		{name: "none names one: empty", wantBundle: "", wantSession: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &AgentClassSpec{AgentIdentity: tc.classIdentity}
			sess := sessionNaming(tc.sessionIdentity)
			assert.Equal(t, tc.wantBundle, spec.BundleAgentIdentity(sess, ToolBundle{AgentIdentity: tc.bundle}), "BundleAgentIdentity")
			assert.Equal(t, tc.wantSession, spec.SessionAgentIdentity(sess), "SessionAgentIdentity")
		})
	}

	t.Run("nil spec and nil session: the remaining tiers, without a panic", func(t *testing.T) {
		var spec *AgentClassSpec
		assert.Equal(t, "bundle-id", spec.BundleAgentIdentity(nil, ToolBundle{AgentIdentity: "bundle-id"}))
		assert.Equal(t, "session-id", spec.BundleAgentIdentity(sessionNaming("session-id"), ToolBundle{}))
		assert.Empty(t, spec.SessionAgentIdentity(nil))
		assert.Equal(t, "class-id", (&AgentClassSpec{AgentIdentity: "class-id"}).SessionAgentIdentity(nil))
	})
}

func TestRunnerAgentIdentity(t *testing.T) {
	mcp := []AgentClassMCPServerRef{{Name: "gh", Ref: "gh"}}
	sidecars := []AgentClassSidecarToolboxRef{{Name: "box", Ref: "box"}}
	cases := []struct {
		name string
		spec *AgentClassSpec
		sess *AgentSession
		mode string
		want string
	}{
		{name: "agent mode with an MCPServer: the class's", spec: &AgentClassSpec{AgentIdentity: "class-id", MCPServers: mcp}, mode: IdentityModeAgent, want: "class-id"},
		{name: "agent mode with an MCPServer, session overrides: the session's", spec: &AgentClassSpec{AgentIdentity: "class-id", MCPServers: mcp}, sess: sessionNaming("session-id"), mode: IdentityModeAgent, want: "session-id"},
		{name: "unset mode behaves as agent", spec: &AgentClassSpec{AgentIdentity: "class-id", ToolBundles: bundlesNaming("")}, mode: "", want: "class-id"},
		{name: "sidecar-only class: none, the sidecar resolves controller-side", spec: &AgentClassSpec{AgentIdentity: "class-id", SidecarToolboxes: sidecars}, sess: sessionNaming("session-id"), mode: IdentityModeAgent, want: ""},
		{name: "userPassthrough: none, the runner reads the SessionUserIdentity", spec: &AgentClassSpec{AgentIdentity: "class-id", MCPServers: mcp}, sess: sessionNaming("session-id"), mode: IdentityModeUserPassthrough, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.spec.RunnerAgentIdentity(tc.sess, tc.mode))
		})
	}
}

func TestRunnerBundleAgentIdentities(t *testing.T) {
	cases := []struct {
		name string
		spec *AgentClassSpec
		sess *AgentSession
		mode string
		want []string
	}{
		{name: "nil spec: none", spec: nil, mode: IdentityModeAgent, want: nil},
		{name: "no bundles: none", spec: &AgentClassSpec{AgentIdentity: "class-id"}, mode: IdentityModeAgent, want: nil},
		{
			name: "bundles that inherit: the class's identity, once",
			spec: &AgentClassSpec{AgentIdentity: "class-id", ToolBundles: bundlesNaming("", "")},
			mode: IdentityModeAgent,
			want: []string{"class-id"},
		},
		{
			name: "bundles that inherit, session overrides the class: the session's, not the class's",
			spec: &AgentClassSpec{AgentIdentity: "class-id", ToolBundles: bundlesNaming("", "")},
			sess: sessionNaming("session-id"),
			mode: IdentityModeAgent,
			want: []string{"session-id"},
		},
		{
			name: "several bundles, repeated and unordered, one inheriting: each name once, sorted",
			spec: &AgentClassSpec{AgentIdentity: "class-id", ToolBundles: bundlesNaming("zeta-id", "", "alpha-id", "zeta-id")},
			mode: IdentityModeAgent,
			want: []string{"alpha-id", "class-id", "zeta-id"},
		},
		{
			name: "userPassthrough: none, every bundle draws on the SessionUserIdentity",
			spec: &AgentClassSpec{AgentIdentity: "class-id", ToolBundles: bundlesNaming("bundle-id", "")},
			sess: sessionNaming("session-id"),
			mode: IdentityModeUserPassthrough,
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.spec.RunnerBundleAgentIdentities(tc.sess, tc.mode))
		})
	}

	t.Run("bundle order does not change the result", func(t *testing.T) {
		a := &AgentClassSpec{ToolBundles: bundlesNaming("one-id", "two-id", "three-id")}
		b := &AgentClassSpec{ToolBundles: bundlesNaming("three-id", "one-id", "two-id")}
		assert.Equal(t, a.RunnerBundleAgentIdentities(nil, IdentityModeAgent), b.RunnerBundleAgentIdentities(nil, IdentityModeAgent))
	})
}
