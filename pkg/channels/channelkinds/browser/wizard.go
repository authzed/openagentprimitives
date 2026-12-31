package browser

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/wizardkeys"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
)

const (
	agentClassPrompt  = "Show this AgentClass's output in the session view"
	channelNamePrompt = "Channel resource name"
)

// outputWizard sets up the one browser Channel a person authors: the role=output
// half of an agent whose result is read in the session view. Every other browser
// Channel belongs to one conversation and is built by the process serving it, so
// any other role is refused.
//
// It asks only what every Channel has. A bundle install answers both questions
// itself, so declaring `{kind: browser, role: output}` needs nobody at a
// terminal.
type outputWizard struct{}

func refuseRole(role string) error {
	if role == spiceboxv1alpha1.ChannelRoleOutput {
		return nil
	}
	return fmt.Errorf("a %s Channel is created by the process that serves the conversation, so there is nothing to set up here; only role=%s, which sends an agent's output to the session view, can be created by hand",
		KindName, spiceboxv1alpha1.ChannelRoleOutput)
}

// Inputs implements channelkinds.Wizard.
func (outputWizard) Inputs(ctx context.Context, in channelkinds.WizardInput) ([]oap.Question, error) {
	if err := refuseRole(in.Role); err != nil {
		return nil, err
	}
	classQuestion, class, known, err := wizardkeys.AgentClassQuestion(ctx, in, agentClassPrompt)
	if err != nil {
		return nil, err
	}
	nameQuestion := oap.Question{
		Name: wizardkeys.KeyChannelName, Type: oap.QString, Prompt: channelNamePrompt,
	}
	// A default derived from a class nobody picked would be accepted by a blank
	// answer, so it is offered only when the class is a fact.
	if known {
		nameQuestion.Default = class + "-view"
	}
	return []oap.Question{classQuestion, nameQuestion}, nil
}

// Handoff implements channelkinds.Wizard: there is no external service.
func (outputWizard) Handoff(_ context.Context, in channelkinds.WizardInput) (*channelkinds.HandoffSpec, error) {
	return nil, refuseRole(in.Role)
}

// Resolve implements channelkinds.Wizard: nothing is derived.
func (outputWizard) Resolve(_ context.Context, in channelkinds.WizardInput, _ map[string]string) (map[string]string, error) {
	return nil, refuseRole(in.Role)
}

// Result implements channelkinds.Wizard. No Secret is produced and none is
// referenced: this kind has no credential, and a reference to a Secret nothing
// writes would leave the Channel Valid=False.
func (outputWizard) Result(in channelkinds.WizardInput, answers map[string]string) (channelkinds.WizardOutput, error) {
	if err := refuseRole(in.Role); err != nil {
		return channelkinds.WizardOutput{}, err
	}
	class, name := answers[wizardkeys.KeyAgentClass], answers[wizardkeys.KeyChannelName]
	switch {
	case in.Namespace == "":
		return channelkinds.WizardOutput{}, errors.New("namespace required")
	case class == "":
		return channelkinds.WizardOutput{}, errors.New("an AgentClass is required")
	case name == "":
		return channelkinds.WizardOutput{}, errors.New("a Channel name is required")
	}
	return channelkinds.WizardOutput{
		ChannelManifest: &spiceboxv1alpha1.Channel{
			TypeMeta:   metav1.TypeMeta{APIVersion: "agentprimitives.authzed.com/v1alpha1", Kind: "Channel"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: in.Namespace},
			Spec: spiceboxv1alpha1.ChannelSpec{
				Kind:       KindName,
				Role:       spiceboxv1alpha1.ChannelRoleOutput,
				AgentClass: class,
			},
		},
		Notes: []string{
			"This agent's output is read in the session view; nothing is posted anywhere else, so nobody is notified when a run finishes or waits for an approval.",
			"The session view names no members, so an input Channel nobody starts by hand (a schedule, a webhook) needs its owners named: spec.owner.explicit for one person, or spec.owner.ownerless.permission for a group. They read the result and answer the approvals.",
			"For such an input Channel, also set spec.authz.session.interactPermission on the AgentClass, e.g. \"group:data-leads#member\". It cannot be worked out from this output, and the AgentClass stays Valid=False without it.",
		},
	}, nil
}
