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
	// browserBootSkip: the operator recorded the pod as failed. Boot without
	// this browser: the mid-session refresher reports the failure, and picks
	// the browser up if its pod recovers.
	browserBootSkip
)

// browserBootDecision is the pure core of the boot pass's per-browser branch.
// The boot loop calls it again on each refreshed snapshot while polling, so a
// browser pod the operator classifies as failed mid-poll is skipped at once
// rather than waited out and the whole session failed over it.
//
// A reflected IP wins over everything: a PodFailure left on a snapshot whose
// pod has an IP is stale. The operator records a failure only once a runner
// has run before (ahead of that it fails the session itself), so a skip here is
// a session that was already serving, exactly the case a failed sidecar is
// booted past.
func browserBootDecision(rt spiceboxv1alpha1.ResolvedBrowserToolbox) browserBootAction {
	switch {
	case rt.BrowserPodIP != "":
		return browserBootSynthesize
	case rt.PodFailure != nil:
		return browserBootSkip
	default:
		return browserBootPoll
	}
}
