package agentsession_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
)

// TestBuildRunnerRBAC_ModelSecretRule pins the runner's API read of its model
// credential to the catalog case, where the key lives in the operator-owned
// per-session Secret and may be rotated in place. A bring-your-own APIKey
// names a user Secret that can hold other keys the pod mounts only one of, so
// granting a read on it would widen what the runner can see.
func TestBuildRunnerRBAC_ModelSecretRule(t *testing.T) {
	const userSecret = "llm-creds"
	const sessionSecret = "s1-memory-token"
	cases := []struct {
		name      string
		settings  *spiceboxv1alpha1.EffectiveSettings
		wantNames []string
	}{
		{name: "nil effective settings: no model Secret rule", settings: nil},
		{
			name: "bring-your-own APIKey: no rule naming the user Secret",
			settings: func() *spiceboxv1alpha1.EffectiveSettings {
				es := &spiceboxv1alpha1.EffectiveSettings{}
				es.Model.APIKey = spiceboxv1alpha1.SecretKeyRef{Name: userSecret, Key: "anthropic"}
				return es
			}(),
		},
		{
			name: "catalog-sourced: exactly the per-session Secret",
			settings: func() *spiceboxv1alpha1.EffectiveSettings {
				es := &spiceboxv1alpha1.EffectiveSettings{}
				es.ModelTokenSource = &spiceboxv1alpha1.NamespacedSecretKeyRef{Namespace: "agentprimitives-system", Name: "model-default-token", Key: "token"}
				es.Model.APIKey = spiceboxv1alpha1.SecretKeyRef{Name: sessionSecret, Key: "llm-api-key"}
				return es
			}(),
			wantNames: []string{sessionSecret},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default", UID: "uid-1"},
				Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "ac1"},
			}
			sess.Status.EffectiveSettings = tc.settings
			_, role, _, _, _ := agentsession.BuildRunnerRBAC(sess, nil, "tok", nil, nil, "", "", "", "", "", "", nil)

			var got []string
			for _, r := range role.Rules {
				if len(r.Resources) != 1 || r.Resources[0] != "secrets" {
					continue
				}
				for _, n := range r.ResourceNames {
					if n == userSecret || n == sessionSecret {
						got = append(got, n)
					}
				}
			}
			assert.Equal(t, tc.wantNames, got)
		})
	}
}
