package runner

import (
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/turn"
)

// SessionTranscript returns the transcript client for sess's own conversation.
// A deleted session of the same name leaves its turns in the same memory scope;
// they are not this session's and it must neither resume from them nor show
// them to its model (see turn.NewSessionAppender).
func SessionTranscript(mem memory.Memory, sess *spiceboxv1alpha1.AgentSession) *turn.Appender {
	return turn.NewSessionAppender(mem,
		memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name},
		sessionInstance(sess), sess.Spec.ForkedFrom != "")
}

// sessionInstance names the AgentSession object a runner serves; the zero value,
// which owns every record, when there is none (local mode, unit fixtures).
func sessionInstance(sess *spiceboxv1alpha1.AgentSession) memory.SessionInstance {
	if sess == nil {
		return memory.SessionInstance{}
	}
	return memory.SessionInstance{UID: string(sess.UID), CreatedAt: sess.CreationTimestamp.Time}
}
