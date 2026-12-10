package approval

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// FromApplied maps a generic interaction_applied payload onto the Decision a
// blocked runner gate is waiting for, dispatching on the category's REGISTERED
// resume policy. The bool is false when nothing should be delivered — either
// the category declares ResumeNone, or it is not registered in this binary.
//
// This exists as ONE function because it used to exist as two switches over
// category names: cmd/runner's handleInteractionAppliedMessage and the e2e
// harness's subscribeFactoryInteractionApplied, the latter carrying a comment
// promising it was "kept in lockstep" with the former. It was not. The harness
// copy never grew the tool_approval or info_leakage cases, and when the plan
// gate registered plan_phase / plan_amendment neither copy grew those — so an
// approved plan published its prompt, took the click, and then blocked until
// its approval timeout. Both call sites now dispatch off the registry, so a new
// category is wired by declaring Resume on its registration and nowhere else.
//
// registered reports whether the category was found at all, so a caller can log
// the difference between "declared as non-resuming" and "this binary has never
// heard of it" — the second is a wiring bug whose only symptom is a hang.
func FromApplied(pl channelevents.InteractionAppliedPayload) (d Decision, deliver bool, registered bool) {
	cat, ok := channelinteractions.Get(pl.Category)
	if !ok {
		return Decision{}, false, false
	}

	// The person, kept WHOLE. Flattening DecidedBy to its external id here and
	// reconstructing an identity from that string downstream is what put a raw
	// email in front of SpiceDB; the structured identity is right here and is
	// the only thing that canonicalizes correctly for every channel.
	var approverID string
	var approver identity.Principal
	if pl.DecidedBy != nil {
		approverID = pl.DecidedBy.ExternalID.String()
		approver = pl.DecidedBy.Principal()
	}

	switch cat.Resume {
	case channelinteractions.ResumeChoice:
		// InteractionAppliedPayload has no Action field: the N-way answer rides
		// in OutcomeText, which the gate switches on. Approved/denied alone
		// cannot express "which one".
		return Decision{
			Action:     pl.OutcomeText,
			ApproverID: approverID,
			Approver:   approver,
			Reason:     pl.Reason,
		}, true, true

	case channelinteractions.ResumeApproval:
		// Denied and expired both resume as false; only an explicit approval is
		// true. A client-side timeout that already forgot the request makes the
		// false a no-op.
		//
		// ResponseSupplied is the applied envelope's record that the decider
		// also typed an answer (a login code). The answer is not on the
		// envelope; the Orchestrator attaches it from its own live message.
		return Decision{
			Approved:         pl.Outcome == channelevents.OutcomeApproved,
			ApproverID:       approverID,
			Approver:         approver,
			Reason:           pl.Reason,
			ResponseSupplied: pl.ResponseSupplied,
		}, true, true

	default:
		return Decision{}, false, true
	}
}

// DeliverResponseEnvelope decodes a raw KindInteractionResponse message and
// hands its text to the Orchestrator, which keeps it only for a request this
// process is waiting on and joins it to that request's decision.
//
// One function for the runner and the e2e harness, for the reason FromApplied
// is: two decoders of one message drift, and here a drifted one could log or
// keep a secret. The text is a typed login code or the like. The error this
// returns names what was wrong with the message and the request it was for,
// never its content, so a caller can log it as it stands.
func (o *Orchestrator) DeliverResponseEnvelope(data []byte) error {
	var env channelevents.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return errors.New("interaction response: undecodable envelope")
	}
	if env.Kind != channelevents.KindInteractionResponse {
		return fmt.Errorf("interaction response: unexpected kind %q", env.Kind)
	}
	var pl channelevents.InteractionResponsePayload
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		return errors.New("interaction response: undecodable payload")
	}
	if pl.Category == "" || pl.RequestRef == "" || pl.Text == "" {
		return fmt.Errorf("interaction response: incomplete payload (category %q, request %q)", pl.Category, pl.RequestRef)
	}
	cat, ok := channelinteractions.Get(pl.Category)
	if !ok || cat.Response != channelinteractions.ResponseTransient {
		return fmt.Errorf("interaction response: category %q declares no transient response (request %q)", pl.Category, pl.RequestRef)
	}
	o.DeliverResponse(pl.RequestRef, pl.Text)
	return nil
}
