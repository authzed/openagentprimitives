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

const channelsdMintPolicyName = "agentsession-channelsd-mint.agentprimitives.authzed.com"

func channelsdMintTestSession(name, mark string) *spiceboxv1alpha1.AgentSession {
	s := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			Class:  "demo-agent",
			Prompt: spiceboxv1alpha1.PromptSource{Inline: "hello"},
		},
	}
	if mark != "" {
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationChannelsdMintedFor: mark}
	}
	return s
}

// installChannelsdMintPolicy creates the channelsd-mint policy and binding
// exactly as the install bundle ships them, then waits until the apiserver
// enforces it.
func installChannelsdMintPolicy(t *testing.T, ctx context.Context, env *testenv.Env) {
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
		if d.GetName() != channelsdMintPolicyName {
			continue
		}
		require.NoError(t, env.Client.Create(ctx, d), "create %s %s", d.GetKind(), d.GetName())
		installed++
	}
	require.Equal(t, 2, installed, "the bundle must ship the channelsd-mint policy AND its binding")

	untrusted := impersonatingClient(t, env, untrustedUser)
	probe := channelsdMintTestSession("channelsd-mint-activation-probe", "c1/probe")
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := untrusted.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		if apierrors.IsForbidden(err) {
			return
		}
		require.Truef(t, err == nil, "unexpected error while waiting for the policy to activate: %v", err)
		require.Truef(t, time.Now().Before(deadline), "the channelsd-mint policy did not start enforcing within 30s")
		time.Sleep(200 * time.Millisecond)
	}
}

// TestAgentSessionChannelsdMintPolicy proves, against a real API server, that
// the shipped policy makes channelsd's creator mark unforgeable: nobody but
// channelsd and the operator can create a session carrying it (which would let
// a session made under a conversation's name pass for channelsd's mint and
// receive that conversation's messages), or add, change or remove one. Sessions
// that never carry the mark are untouched, as are writes that leave it as it
// was.
func TestAgentSessionChannelsdMintPolicy(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	installChannelsdMintPolicy(t, ctx, env)

	untrusted := impersonatingClient(t, env, untrustedUser)
	channelsd := impersonatingClient(t, env, channelsdSAUser)
	operator := impersonatingClient(t, env, operatorSAUser)
	forbidden := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		assert.True(t, apierrors.IsForbidden(err), "expected Forbidden, got: %v", err)
		assert.Contains(t, err.Error(), "only channelsd and the agentprimitives operator may set, change or remove")
	}
	get := func(t *testing.T, name string) *spiceboxv1alpha1.AgentSession {
		t.Helper()
		var s spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &s))
		return &s
	}

	t.Run("user CREATE carrying the mark: refused", func(t *testing.T) {
		forbidden(t, untrusted.Create(ctx, channelsdMintTestSession("user-premarked", "c1/abc")))
	})
	t.Run("user CREATE without the mark: allowed, so an ordinary session starts as before", func(t *testing.T) {
		assert.NoError(t, untrusted.Create(ctx, channelsdMintTestSession("user-plain", "")))
	})
	t.Run("channelsd CREATE carrying the mark: allowed", func(t *testing.T) {
		assert.NoError(t, channelsd.Create(ctx, channelsdMintTestSession("channelsd-minted", "c1/abc")))
	})
	t.Run("operator CREATE carrying the mark: allowed", func(t *testing.T) {
		assert.NoError(t, operator.Create(ctx, channelsdMintTestSession("operator-marked", "c1/abc")))
	})
	t.Run("user UPDATE adding the mark: refused", func(t *testing.T) {
		s := get(t, "user-plain")
		s.Annotations = map[string]string{spiceboxv1alpha1.AnnotationChannelsdMintedFor: "c1/abc"}
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("user UPDATE changing the mark: refused", func(t *testing.T) {
		s := get(t, "channelsd-minted")
		s.Annotations[spiceboxv1alpha1.AnnotationChannelsdMintedFor] = "c1/other"
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("user UPDATE removing the mark: refused", func(t *testing.T) {
		s := get(t, "channelsd-minted")
		delete(s.Annotations, spiceboxv1alpha1.AnnotationChannelsdMintedFor)
		forbidden(t, untrusted.Update(ctx, s))
	})
	t.Run("user UPDATE leaving the mark as it was: allowed", func(t *testing.T) {
		s := get(t, "channelsd-minted")
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		s.Labels["touched"] = "yes"
		assert.NoError(t, untrusted.Update(ctx, s))
	})
}
