package pipeline

import (
	"context"
	"errors"
	"fmt"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
)

// RetireUnansweredInteractions resolves as expired every prompt that sess, now
// ended, still lists as pending, so its card stops offering actions nobody can
// take. Only categories with a bound channelinteractions.UnansweredOutcome are
// retired. For the rest, the producer that raised the prompt reports its
// timeout.
//
// It goes through HandleInteractionApplied, the path a producer's own timeout
// report takes: the outcome is retained and published, then the entry and its
// condition are cleared in one write. The entry is the only record of work left
// to do. A failure before the clear leaves it in place for the next call, and
// the retained outcome, when the prompt has a parked-prompt record, keeps that
// call from resolving the card twice.
func (p *Pipeline) RetireUnansweredInteractions(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) error {
	switch sess.Status.Phase {
	case spiceboxv1alpha1.AgentSessionPhaseSucceeded, spiceboxv1alpha1.AgentSessionPhaseFailed:
	default:
		return nil
	}
	var failures []error
	for _, entry := range sess.Status.PendingInteractions {
		unanswered, bound := channelinteractions.UnansweredFor(entry.Category)
		if !bound {
			continue
		}
		text, ok := unanswered(sess, entry.RequestID)
		if !ok {
			continue
		}
		env, err := channelevents.BuildEnvelope(sess.Namespace, sess.Name, channelevents.KindInteractionApplied,
			channelevents.InteractionAppliedPayload{
				AgentSessionRef: channelevents.SessionRef{Namespace: sess.Namespace, Name: sess.Name},
				Category:        entry.Category,
				RequestRef:      entry.RequestID,
				Outcome:         channelevents.OutcomeExpired,
				OutcomeText:     text,
			})
		if err == nil {
			err = p.HandleInteractionApplied(ctx, env)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("retire unanswered %s (session %s/%s, requestRef %q): %w",
				entry.Category, sess.Namespace, sess.Name, entry.RequestID, err))
		}
	}
	return errors.Join(failures...)
}
