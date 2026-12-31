package agentsession

import (
	"context"
	"fmt"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
)

// reusedNameRefusal returns why sess must not start, or "" when it may: a
// session deleted earlier under the same name had a conversation.
//
// A session's memory scope is keyed by its name, and its transcript outlives it
// as append-only audit evidence. A new session under that name would open onto
// the old conversation: its runner takes the first message as already placed
// and never answers it, and anyone who may view the new session reads the old
// one's transcript, whoever owned it. channelsd avoids this by choosing a name
// no session has used (freshSessionName); this covers every other creator, such
// as `oap agent run --name` and `kubectl apply`.
//
// Asked once, on the first reconcile, while the finalizer is still absent and
// so before this session's own runner can have written anything. A session
// whose creator pre-stamped the finalizer (channelsd, the restart path) is not
// asked, nor is a child the operator created (AnnotationOperatorCreatedBy),
// whose copied history is the point. Inbox turns are not a conversation: a
// creator may queue the new session's first message before it is reconciled.
func (r *Reconciler) reusedNameRefusal(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (string, error) {
	if r.Transcripts == nil {
		return "", nil
	}
	if _, child := sess.Annotations[spiceboxv1alpha1.AnnotationOperatorCreatedBy]; child {
		return "", nil
	}
	turns, err := turn.ReadAll(ctx, r.Transcripts, memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name})
	if err != nil {
		return "", fmt.Errorf("read the transcript recorded under %s/%s: %w", sess.Namespace, sess.Name, err)
	}
	for _, t := range turns {
		if t.Role != "inbox" {
			return fmt.Sprintf("a deleted session named %q already had a conversation, which is kept as audit evidence and would be resumed by this one; "+
				"create the session under a name not used before", sess.Name), nil
		}
	}
	return "", nil
}
