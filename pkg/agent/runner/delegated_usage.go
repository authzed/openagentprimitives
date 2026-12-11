package runner

import (
	"context"
	"log/slog"
	"sync"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// delegatedUsage is what a goal run's finished children spent, as the run's
// own budget counts it. The runner never charges a child itself: the
// SubagentRequest controller charges each finished child to the run, once, in
// the run's status.delegatedUsage (whether or not the run was still waiting on
// it), and this reads that total back before every budget check. So a child
// that finished after its delegate call timed out is counted, a child the
// waiting call observed is not counted twice, and a restarted runner starts
// from the same total. Zero value is ready (and reads nothing).
type delegatedUsage struct {
	mu sync.Mutex
	// last is the most recent total read. Charges are only ever added, so on
	// a failed read the last total is still a floor, never an over-count.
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
			slog.Default().Info("read the goal run's charged delegated usage failed; using the last total read",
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
