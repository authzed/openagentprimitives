package runner

import (
	"context"
	"log/slog"
	"sync"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// delegatedUsage is what a goal run's children count against its own budget:
// the actual usage of finished children, and the allotment of each child not
// yet charged. The runner never charges a child itself: the SubagentRequest
// controller holds each admitted child's allotment in the run's
// status.outstandingAllotments and, when the child finishes, replaces it with
// the child's usage in status.delegatedUsage in one write (whether or not the
// run was still waiting on it). This reads both back before every budget
// check. So a child still running after its delegate call timed out holds
// its share, a child that finished is counted once, and a restarted runner
// starts from the same total. Zero value is ready (and reads nothing).
type delegatedUsage struct {
	mu sync.Mutex
	// last is the most recent total read, used again when a read fails. It
	// can be stale in either direction (a child that finished under its
	// allotment lowers the total), so a failed read is logged every time.
	last spiceboxv1alpha1.AgentSessionProgress
}

// withDelegated adds the charged total to the session's own counters, in the
// shape Budget.Check takes. A read error is logged and the last total read is
// used.
func (l *Loop) withDelegated(ctx context.Context, turns int32, input, output int64) (int32, int64, int64) {
	d := &l.delegated
	d.mu.Lock()
	defer d.mu.Unlock()
	if l.DelegatedUsage != nil {
		total, err := l.DelegatedUsage(ctx)
		if err != nil {
			slog.Default().Info("read what the goal run's children are counted for failed; using the last total read",
				"session", l.SessionKey.Namespace+"/"+l.SessionKey.Name, "turns", d.last.TurnCount, "err", err.Error())
		} else {
			d.last = total
		}
	}
	return turns + d.last.TurnCount, input + d.last.InputTokens, output + d.last.OutputTokens
}

// GoalRunDelegatedUsage is the Loop's DelegatedUsage reader for sess: nil
// unless sess is a goal run, the only kind of session its children are
// charged to.
func GoalRunDelegatedUsage(sess *spiceboxv1alpha1.AgentSession, st *StatusPatcher) func(context.Context) (spiceboxv1alpha1.AgentSessionProgress, error) {
	if sess == nil || sess.Spec.GoalExecution == nil || st == nil {
		return nil
	}
	return st.DelegatedUsage
}
