package steelthread_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/steelthread"
)

// TestAgentIdentityNames pins which AgentIdentities a capture collects: every
// one the session drew on, by the operator's own bundle-session-class rule,
// plus the class's own even when the session overrides it.
func TestAgentIdentityNames(t *testing.T) {
	cases := []struct {
		name            string
		classIdentity   string
		sessionIdentity string
		bundles         []string // one ToolBundle per entry; "" inherits
		want            []string
	}{
		{name: "class identity only: the class's", classIdentity: "class-id", want: []string{"class-id"}},
		{
			name:          "session overrides the class: the session's, and the class's its replayed class still names",
			classIdentity: "class-id", sessionIdentity: "session-id",
			want: []string{"class-id", "session-id"},
		},
		{
			name:          "class identity, inheriting bundle, session override: both, so the replayed class is valid",
			classIdentity: "class-id", sessionIdentity: "session-id", bundles: []string{""},
			want: []string{"class-id", "session-id"},
		},
		{
			name:          "session override, one bundle names its own, one inherits: all three, sorted",
			classIdentity: "class-id", sessionIdentity: "session-id", bundles: []string{"bundle-id", ""},
			want: []string{"bundle-id", "class-id", "session-id"},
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
			assert.Equal(t, tc.want, steelthread.AgentIdentityNames(sess, class))
		})
	}
}
