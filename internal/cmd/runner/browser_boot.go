package main

import (
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// browserBootAction is what the boot pass does with one resolved browser
// toolbox.
type browserBootAction int

const (
	// browserBootSynthesize: the pod is Ready and its IP is reflected;
	// synthesize its tools.
	browserBootSynthesize browserBootAction = iota
	// browserBootPoll: the pod is still starting; wait for the operator to
	// reflect its PodIP.
	browserBootPoll
	// browserBootFail: the operator recorded the pod as terminally failed, so
	// its IP will not appear; fail the session with that record.
	browserBootFail
)

// browserBootDecision is the pure core of the boot pass's per-browser branch.
// The boot loop calls it again on each refreshed snapshot while polling, so a
// browser pod the operator classifies as failed mid-poll ends the wait at once,
// with the operator's reason, instead of being waited out to a timeout that
// can only report "no IP".
//
// A reflected IP wins over everything: a PodFailure left on a snapshot whose
// pod has an IP is stale.
func browserBootDecision(rt spiceboxv1alpha1.ResolvedBrowserToolbox) browserBootAction {
	switch {
	case rt.BrowserPodIP != "":
		return browserBootSynthesize
	case rt.PodFailure != nil:
		return browserBootFail
	default:
		return browserBootPoll
	}
}

// browserPodFailureDetail renders an operator-recorded browser pod failure for
// the session's boot-failure message.
func browserPodFailureDetail(f *spiceboxv1alpha1.SidecarPodFailure) string {
	if f.Message == "" {
		return f.Reason
	}
	return f.Reason + ": " + f.Message
}
