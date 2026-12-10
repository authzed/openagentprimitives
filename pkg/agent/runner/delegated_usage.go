package runner

import (
	"sync"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// delegatedUsage is what a session's finished children spent, charged to the
// session's own budget. It is only ever charged on a goal run (the runner
// wires the delegate tool's charge hook there alone), whose approved limits
// must cover the work its children do on its behalf. Zero value is ready.
type delegatedUsage struct {
	mu      sync.Mutex
	charged map[string]bool
	turns   int32
	input   int64
	output  int64
}

// ChargeDelegatedUsage adds a finished child's turns and tokens to this
// session's budget accounting. Each request is charged once, however many
// times its resolution is read. Safe from any goroutine.
func (l *Loop) ChargeDelegatedUsage(request string, usage spiceboxv1alpha1.AgentSessionProgress) {
	d := &l.delegated
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.charged == nil {
		d.charged = map[string]bool{}
	}
	if d.charged[request] {
		return
	}
	d.charged[request] = true
	d.turns += usage.TurnCount
	d.input += usage.InputTokens
	d.output += usage.OutputTokens
}

// withTotals adds the charged usage to the session's own counters, in the
// shape Budget.Check takes.
func (d *delegatedUsage) withTotals(turns int32, input, output int64) (int32, int64, int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return turns + d.turns, input + d.input, output + d.output
}

// progress folds the charged usage into the counters written to
// status.progress, so what the session reports as used is what its budget
// counts, and a later delegation is cut from the true remainder.
func (d *delegatedUsage) progress(p Progress) Progress {
	p.TurnCount, p.InputTokens, p.OutputTokens = d.withTotals(p.TurnCount, p.InputTokens, p.OutputTokens)
	return p
}

// GoalRunChargeHook is the delegate tool's charge hook for sess (see
// capability.RunnerEnv.ChargeDelegatedUsage): nil unless sess is a goal run,
// whose approved limits must cover what its children spend. loop is read when
// the hook is called, not when it is built: the runner environment is built
// before the Loop that will receive the charges, and the delegate tool only
// charges from inside that Loop's Run.
func GoalRunChargeHook(sess *spiceboxv1alpha1.AgentSession, loop **Loop) func(string, spiceboxv1alpha1.AgentSessionProgress) {
	if sess == nil || sess.Spec.GoalExecution == nil || loop == nil {
		return nil
	}
	return func(request string, usage spiceboxv1alpha1.AgentSessionProgress) {
		if l := *loop; l != nil {
			l.ChargeDelegatedUsage(request, usage)
		}
	}
}
