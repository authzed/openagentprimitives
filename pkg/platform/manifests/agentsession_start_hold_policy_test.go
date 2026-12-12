//go:build integration

package manifests_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/platform/manifests"
)

const startHoldPolicyName = "agentsession-start-hold.agentprimitives.authzed.com"

func startHoldTestSession(name, hold string) *spiceboxv1alpha1.AgentSession {
	s := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			Class:  "demo-agent",
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "hello"},
		},
	}
	if hold != "" {
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationOperatorStartHold: hold}
	}
	return s
}

// installStartHoldPolicy creates the start-hold policy and binding exactly as
// the install bundle ships them, then waits until the apiserver enforces it.
func installStartHoldPolicy(t *testing.T, ctx context.Context, env *testenv.Env) {
	t.Helper()
	docs, err := manifests.Split(manifests.Install)
	require.NoError(t, err, "split install bundle")
	installed := 0
	for _, d := range docs {
		switch d.GetKind() {
		case "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding":
		default:
			continue
		}
		if d.GetName() != startHoldPolicyName {
			continue
		}
		require.NoError(t, env.Client.Create(ctx, d), "create %s %s", d.GetKind(), d.GetName())
		installed++
	}
	require.Equal(t, 2, installed, "the bundle must ship the start-hold policy AND its binding")

	untrusted := impersonatingClient(t, env, untrustedUser)
	probe := startHoldTestSession("start-hold-activation-probe", "AgentSession/probe")
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := untrusted.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		if apierrors.IsForbidden(err) {
			return
		}
		require.Truef(t, err == nil, "unexpected error while waiting for the policy to activate: %v", err)
		require.Truef(t, time.Now().Before(deadline), "the start-hold policy did not start enforcing within 30s")
		time.Sleep(200 * time.Millisecond)
	}
}

// TestAgentSessionStartHoldPolicy proves the shipped policy makes the operator
// start hold and creator mark the operator's alone, against a real API
// server: nobody else can create a session carrying a creator mark (which
// would pass for the operator's proof that it made the session and let it
// receive what the operator grants a child), add, change or remove one; and
// nobody else can
// create a session pre-held (which would let a forged hold pass for the
// operator's proof that it made the session), release a held one early (its
// runner would boot before its memory is seeded), or hold one. Sessions that
// never carry the hold are untouched, as are writes that leave it as it was.
func TestAgentSessionStartHoldPolicy(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	installStartHoldPolicy(t, ctx, env)

	untrusted := impersonatingClient(t, env, untrustedUser)
	channelsd := impersonatingClient(t, env, channelsdSAUser)
	operator := impersonatingClient(t, env, operatorSAUser)
	forbidden := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		assert.True(t, apierrors.IsForbidden(err), "expected Forbidden, got: %v", err)
		assert.Contains(t, err.Error(), "only the agentprimitives operator may set, change or remove")
	}

	t.Run("user CREATE pre-held: refused", func(t *testing.T) {
		forbidden(t, untrusted.Create(ctx, startHoldTestSession("user-preheld", "SubagentRequest/forged")))
	})
	t.Run("channelsd CREATE pre-held: refused", func(t *testing.T) {
		forbidden(t, channelsd.Create(ctx, startHoldTestSession("channelsd-preheld", "AgentSession/forged")))
	})
	t.Run("user CREATE without the hold: allowed, so an ordinary session starts as before", func(t *testing.T) {
		assert.NoError(t, untrusted.Create(ctx, startHoldTestSession("user-plain", "")))
	})
	t.Run("operator CREATE held: allowed", func(t *testing.T) {
		assert.NoError(t, operator.Create(ctx, startHoldTestSession("operator-held", "AgentSession/parent-uid")))
	})

	get := func(t *testing.T, name string) *spiceboxv1alpha1.AgentSession {
		t.Helper()
		var s spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &s))
		return &s
	}

	t.Run("user UPDATE releasing an operator hold: refused", func(t *testing.T) {
		s := get(t, "operator-held")
		delete(s.Annotations, spiceboxv1alpha1.AnnotationOperatorStartHold)
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("user UPDATE changing an operator hold: refused", func(t *testing.T) {
		s := get(t, "operator-held")
		s.Annotations[spiceboxv1alpha1.AnnotationOperatorStartHold] = "SubagentRequest/someone-else"
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("user UPDATE holding a session: refused", func(t *testing.T) {
		s := get(t, "user-plain")
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationOperatorStartHold: "AgentSession/forged"}
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("user UPDATE leaving the hold as it was: allowed", func(t *testing.T) {
		s := get(t, "operator-held")
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		s.Labels["touched"] = "yes"
		assert.NoError(t, untrusted.Update(ctx, s))
	})
	t.Run("user CREATE carrying a creator mark: refused", func(t *testing.T) {
		s := startHoldTestSession("user-premarked", "")
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationOperatorCreatedBy: "AgentSession/forged"}
		forbidden(t, untrusted.Create(ctx, s))
	})
	t.Run("channelsd CREATE carrying a creator mark: refused", func(t *testing.T) {
		s := startHoldTestSession("channelsd-premarked", "")
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationOperatorCreatedBy: "SubagentRequest/forged"}
		forbidden(t, channelsd.Create(ctx, s))
	})
	t.Run("user UPDATE adding a creator mark: refused", func(t *testing.T) {
		s := get(t, "user-plain")
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationOperatorCreatedBy: "AgentSession/forged"}
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("operator CREATE held and marked: allowed; user UPDATE changing or removing the mark: refused", func(t *testing.T) {
		s := startHoldTestSession("operator-marked", "AgentSession/parent-uid")
		s.Annotations[spiceboxv1alpha1.AnnotationOperatorCreatedBy] = "AgentSession/parent-uid"
		require.NoError(t, operator.Create(ctx, s))

		changed := get(t, "operator-marked")
		changed.Annotations[spiceboxv1alpha1.AnnotationOperatorCreatedBy] = "AgentSession/someone-else"
		forbidden(t, untrusted.Update(ctx, changed))

		removed := get(t, "operator-marked")
		delete(removed.Annotations, spiceboxv1alpha1.AnnotationOperatorCreatedBy)
		forbidden(t, untrusted.Update(ctx, removed))
	})
	t.Run("operator releasing its hold with a merge patch: allowed", func(t *testing.T) {
		s := get(t, "operator-held")
		base := s.DeepCopy()
		delete(s.Annotations, spiceboxv1alpha1.AnnotationOperatorStartHold)
		require.NoError(t, operator.Patch(ctx, s, client.MergeFrom(base)))
		_, held := spiceboxv1alpha1.OperatorStartHold(get(t, "operator-held"))
		assert.False(t, held)
	})
}
