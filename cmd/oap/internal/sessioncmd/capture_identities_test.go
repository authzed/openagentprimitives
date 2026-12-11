package sessioncmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// TestSessionAgentIdentities pins which AgentIdentities a capture collects:
// every one the session drew on, by the operator's own bundle-session-class
// rule, not only the class's.
func TestSessionAgentIdentities(t *testing.T) {
	cases := []struct {
		name            string
		classIdentity   string
		sessionIdentity string
		bundles         []string // one ToolBundle per entry; "" inherits
		want            []string
	}{
		{name: "class identity only: the class's", classIdentity: "class-id", want: []string{"class-id"}},
		{name: "session overrides the class: the session's, not the class's", classIdentity: "class-id", sessionIdentity: "session-id", want: []string{"session-id"}},
		{
			name:          "session override, one bundle names its own, one inherits: both, sorted",
			classIdentity: "class-id", sessionIdentity: "session-id", bundles: []string{"bundle-id", ""},
			want: []string{"bundle-id", "session-id"},
		},
		{name: "a bundle names the session's own identity: once", sessionIdentity: "session-id", bundles: []string{"session-id"}, want: []string{"session-id"}},
		{name: "nothing names one: none", bundles: []string{""}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			class := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{AgentIdentity: tc.classIdentity}}
			for _, b := range tc.bundles {
				class.Spec.ToolBundles = append(class.Spec.ToolBundles, spiceboxv1alpha1.ToolBundle{Name: "b", Class: "c", AgentIdentity: b})
			}
			sess := &spiceboxv1alpha1.AgentSession{Spec: spiceboxv1alpha1.AgentSessionSpec{AgentIdentity: tc.sessionIdentity}}
			assert.Equal(t, tc.want, sessionAgentIdentities(sess, class))
		})
	}
}
