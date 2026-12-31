package browser

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/wizardkeys"
)

// TestWizard_OutputChannel: the questions are exactly the two a bundle install
// answers itself, which is what lets it create this Channel with nobody at a
// terminal, and the Channel references no Secret because nothing writes one.
func TestWizard_OutputChannel(t *testing.T) {
	ctx := context.Background()
	answers := map[string]string{wizardkeys.KeyAgentClass: "demo-agent", wizardkeys.KeyChannelName: "demo-agent-view"}
	in := channelkinds.WizardInput{Namespace: "default", Role: spiceboxv1alpha1.ChannelRoleOutput, Seeded: answers}
	w := (&Kind{}).Wizard()

	qs, err := w.Inputs(ctx, in)
	require.NoError(t, err)
	require.NoError(t, channelkinds.ValidateInputs(qs))
	names := make([]string, 0, len(qs))
	for _, q := range qs {
		names = append(names, q.Name)
	}
	assert.Equal(t, []string{wizardkeys.KeyAgentClass, wizardkeys.KeyChannelName}, names)

	handoff, err := w.Handoff(ctx, in)
	require.NoError(t, err)
	assert.Nil(t, handoff)

	out, err := w.Result(in, answers)
	require.NoError(t, err)
	assert.Nil(t, out.SecretManifest)
	require.NotNil(t, out.ChannelManifest)
	assert.Equal(t, "demo-agent-view", out.ChannelManifest.Name)
	assert.Equal(t, "default", out.ChannelManifest.Namespace)
	assert.Equal(t, spiceboxv1alpha1.ChannelSpec{
		Kind: KindName, Role: spiceboxv1alpha1.ChannelRoleOutput, AgentClass: "demo-agent",
	}, out.ChannelManifest.Spec)

	// What a schedule or webhook beside this output still needs. Each is a
	// field its controller refuses to go Valid without.
	notes := strings.Join(out.Notes, "\n")
	for _, field := range []string{"spec.owner.explicit", "spec.owner.ownerless.permission", "spec.authz.session.interactPermission"} {
		assert.Contains(t, notes, field)
	}
}

// TestWizard_RefusesEveryOtherRole: a conversation's Channel is minted by the
// process serving it, so one created by hand would be a Channel nothing reads.
func TestWizard_RefusesEveryOtherRole(t *testing.T) {
	ctx := context.Background()
	w := (&Kind{}).Wizard()
	for _, role := range append(spiceboxv1alpha1.AllChannelRoles(), "") {
		if role == spiceboxv1alpha1.ChannelRoleOutput {
			continue
		}
		t.Run("role="+role, func(t *testing.T) {
			in := channelkinds.WizardInput{Namespace: "default", Role: role}
			qs, err := w.Inputs(ctx, in)
			require.Error(t, err)
			assert.Nil(t, qs)
			assert.Contains(t, err.Error(), "role=output")
			_, err = w.Result(in, map[string]string{wizardkeys.KeyAgentClass: "a", wizardkeys.KeyChannelName: "b"})
			assert.Error(t, err)
		})
	}
}
