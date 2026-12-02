//go:build integration

// pkg/apis/v1alpha1/agentsession_validation_test.go
//
// Integration test for the AgentSessionSpec CEL validation gating
// spec.parent immutability:
//   - unset -> set is legal (a delegated child names its parent once).
//   - set -> the same value is legal (a re-apply must not be rejected).
//   - set -> a different value is REJECTED (repointing would silently move a
//     running session's approval and transcript-read standing to a
//     different set of humans).
//   - set -> unset is REJECTED (removing parent must not silently detach
//     standing either).
//
// Runs against a real envtest apiserver (via pkg/controllers/testenv) so the
// assertion exercises the generated CRD's XValidation rule directly, not a
// Go-level pre-check that could drift from what's actually installed. This
// is the repo's first XValidation marker to use oldSelf (transition
// semantics) and whole-object `==`, so nothing else proves this CEL shape
// survives the apiserver's type-checker — see the sibling pattern in
// agentclass_validation_test.go, which this mirrors.
package v1alpha1_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// newParentTestSession builds a minimally-valid AgentSession (class + prompt
// are the only spec-required fields) with the given name, for exercising the
// spec.parent immutability CEL rule in isolation.
func newParentTestSession(name string) *v1alpha1.AgentSession {
	return &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.AgentSessionSpec{
			Class:  "demo-agent",
			Prompt: v1alpha1.PromptSource{Inline: "hello"},
		},
	}
}

func TestAgentSessionParentImmutableCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	parentA := v1alpha1.NamespacedRef{Namespace: "default", Name: "session-a"}
	parentB := v1alpha1.NamespacedRef{Namespace: "default", Name: "session-b"}

	t.Run("unset to set: allowed (first set is legal)", func(t *testing.T) {
		sess := newParentTestSession("parent-unset-to-set")
		require.NoError(t, env.Client.Create(ctx, sess), "creating with no parent")

		sess.Spec.Parent = parentA.DeepCopy()
		assert.NoError(t, env.Client.Update(ctx, sess), "setting parent for the first time must be allowed")
	})

	t.Run("A to A: allowed (a re-apply must not be rejected)", func(t *testing.T) {
		sess := newParentTestSession("parent-noop-update")
		sess.Spec.Parent = parentA.DeepCopy()
		require.NoError(t, env.Client.Create(ctx, sess), "creating with parent already set")

		var fresh v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before re-apply")
		fresh.Spec.Parent = parentA.DeepCopy()
		assert.NoError(t, env.Client.Update(ctx, &fresh), "re-applying the same parent value must be a no-op, not a rejection")
	})

	// This is the load-bearing case: a rule that only refuses REMOVING parent
	// would still pass every other case here and fail only here.
	t.Run("A to B: rejected (repointing to a different session)", func(t *testing.T) {
		sess := newParentTestSession("parent-repoint-rejected")
		sess.Spec.Parent = parentA.DeepCopy()
		require.NoError(t, env.Client.Create(ctx, sess), "creating with parent already set")

		var fresh v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before repoint attempt")
		fresh.Spec.Parent = parentB.DeepCopy()
		err := env.Client.Update(ctx, &fresh)
		require.Error(t, err, "repointing parent to a different session must be rejected")
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.parent is immutable once set")
	})

	t.Run("A to unset: rejected (clearing parent once set)", func(t *testing.T) {
		sess := newParentTestSession("parent-remove-rejected")
		sess.Spec.Parent = parentA.DeepCopy()
		require.NoError(t, env.Client.Create(ctx, sess), "creating with parent already set")

		var fresh v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before removal attempt")
		fresh.Spec.Parent = nil
		err := env.Client.Update(ctx, &fresh)
		require.Error(t, err, "removing parent once set must be rejected")
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.parent is immutable once set")
	})
}

// TestAgentSessionForkedFromImmutableCEL pins spec.forkedFrom as fully
// immutable after create: unlike parent, it may not even be ADDED later. The
// field is creator-chosen and unverified, so a value that could change after
// the operator first reconciled the session would be a lever with no owner.
func TestAgentSessionForkedFromImmutableCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	const msg = "spec.forkedFrom is immutable"
	cases := []struct {
		name       string
		createWith string
		updateTo   string
		wantErr    bool
	}{
		{name: "A to A: allowed (a re-apply is a no-op)", createWith: "session-a", updateTo: "session-a", wantErr: false},
		{name: "unset to unset: allowed (unrelated spec edits are untouched)", createWith: "", updateTo: "", wantErr: false},
		{name: "unset to A: rejected (adding after create)", createWith: "", updateTo: "session-a", wantErr: true},
		{name: "A to unset: rejected (removing)", createWith: "session-a", updateTo: "", wantErr: true},
		{name: "A to B: rejected (repointing)", createWith: "session-a", updateTo: "session-b", wantErr: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newParentTestSession(fmt.Sprintf("forkedfrom-%d", i))
			sess.Spec.ForkedFrom = tc.createWith
			require.NoError(t, env.Client.Create(ctx, sess), "create")

			var fresh v1alpha1.AgentSession
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before update")
			fresh.Spec.ForkedFrom = tc.updateTo
			fresh.Spec.Prompt.Inline = "edited"
			err := env.Client.Update(ctx, &fresh)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
			assert.Contains(t, err.Error(), msg)
		})
	}
}

// A session's name is stamped as a label value on its pods, claims and network
// policies, and is one token of its message subjects and authorization object
// id. A name the API server would otherwise accept (253 bytes, dots) used to be
// admitted and then never run. The CRD refuses it at creation instead, with a
// message that states the rule, and admits everything up to the limit.
func TestAgentSessionNameCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	cases := []struct {
		name        string
		sessionName string
		wantErr     string
	}{
		{name: "short name: admitted", sessionName: "name-rule-short"},
		{name: "62 bytes: admitted", sessionName: "name-rule-" + strings.Repeat("a", 52)},
		{name: "63 bytes, the limit: admitted", sessionName: "name-rule-" + strings.Repeat("a", 53)},
		{
			name:        "64 bytes: refused, naming the limit",
			sessionName: "name-rule-" + strings.Repeat("a", 54),
			wantErr:     "metadata.name must be at most 63 characters",
		},
		{
			name:        "253 bytes, the longest the API server allows: refused, naming the limit",
			sessionName: "name-rule-" + strings.Repeat("a", 243),
			wantErr:     "metadata.name must be at most 63 characters",
		},
		{
			name:        "short dotted name: refused, naming the dot",
			sessionName: "name-rule.dotted",
			wantErr:     "metadata.name must not contain a dot",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := env.Client.Create(ctx, newParentTestSession(tc.sessionName))

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "a name its own pods cannot carry must be refused at creation")
			assert.True(t, apierrors.IsInvalid(err), "want an Invalid admission error, got %v", err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	// The platform's own composers must never be the ones refused: the longest
	// names they produce are admitted.
	t.Run("longest delegated child name: admitted", func(t *testing.T) {
		parent := "name-rule-" + strings.Repeat("p", 53)
		child := v1alpha1.SubagentRequestGenerateName(parent) + "x7k2p" + v1alpha1.DelegatedChildNameSuffix
		sess := newParentTestSession(child)
		sess.Spec.Parent = &v1alpha1.NamespacedRef{Namespace: "default", Name: parent}

		require.NoError(t, env.Client.Create(ctx, sess))

		var got v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &got))
		require.NotNil(t, got.Spec.Parent)
		assert.Equal(t, parent, got.Spec.Parent.Name,
			"the child's name no longer spells its parent out, so spec.parent is what ties them")
	})
}
