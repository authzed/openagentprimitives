package main

import (
	"context"
	"fmt"
	"log/slog"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/notice"
)

// browserFailureReportedAnnotation holds, as a JSON object, the browser-name →
// failure-fingerprint map the runner has already reported. The browser twin of
// sidecarFailureReportedAnnotation, kept under its own key so each refresher's
// annotation is always its own complete set.
const browserFailureReportedAnnotation = "agentprimitives.authzed.com/browser-failure-reported"

// browserSynth builds the tools of one resolved browser toolbox whose pod is
// Ready. The boot pass and the mid-session refresher share one, so a pod
// replaced mid-session is reached exactly the way the first one was.
type browserSynth func(ctx context.Context, rt spiceboxv1alpha1.ResolvedBrowserToolbox) ([]tool.Tool, error)

// newlyReadyBrowsers returns the resolved browser toolboxes needing
// (re-)synthesis: a reflected BrowserPodIP that is either absent from
// prevSynthed or differs from the one recorded there. It covers a pod that
// became Ready after a boot that started without it, and a pod the operator
// recreated (after an eviction or a node drain) under a new address, whose old
// tools would otherwise keep dialing an address nothing answers on.
//
// Keyed by ResolvedBrowserToolbox.Name (the LLM-facing prefix, unique per
// class ref) and valued by the BrowserPodIP last synthesized for it.
func newlyReadyBrowsers(prevSynthed map[string]string, resolved []spiceboxv1alpha1.ResolvedBrowserToolbox) []spiceboxv1alpha1.ResolvedBrowserToolbox {
	var out []spiceboxv1alpha1.ResolvedBrowserToolbox
	for _, rt := range resolved {
		if rt.BrowserPodIP == "" {
			continue
		}
		if prevIP, ok := prevSynthed[rt.Name]; ok && prevIP == rt.BrowserPodIP {
			continue
		}
		out = append(out, rt)
	}
	return out
}

// failedBrowser reports whether the operator has recorded rt's pod as failed. A
// record left beside a reflected address is stale (the pod is Ready), exactly
// as browserBootDecision reads it.
func failedBrowser(rt spiceboxv1alpha1.ResolvedBrowserToolbox) bool {
	return rt.PodFailure != nil && rt.BrowserPodIP == ""
}

// terminallyFailedBrowsers returns the browser toolboxes whose recorded pod
// failure has not been reported yet: its fingerprint differs from the one in
// prevNotified. The dedup key is the FAILURE, not the browser, for the reason
// terminallyFailedSidecars gives.
func terminallyFailedBrowsers(prevNotified map[string]string, resolved []spiceboxv1alpha1.ResolvedBrowserToolbox) []spiceboxv1alpha1.ResolvedBrowserToolbox {
	var out []spiceboxv1alpha1.ResolvedBrowserToolbox
	for _, rt := range resolved {
		if !failedBrowser(rt) {
			continue
		}
		if prev, ok := prevNotified[rt.Name]; ok && prev == podFailureFingerprint(rt.PodFailure) {
			continue
		}
		out = append(out, rt)
	}
	return out
}

// newBrowserToolRefresher builds the runner.Loop.ToolRefresher closure for
// browser toolboxes, the counterpart of newSidecarToolRefresher. At the top of
// each turn it re-reads the session and:
//
//   - reports a browser pod the operator recorded as failed, to the user once
//     per failure for the life of the session and to the agent once per failure
//     per runner process, so a turn never proceeds as if a browser it was
//     promised were there;
//   - synthesizes the tools of a browser pod that became Ready, or was
//     recreated under a new address, and hands them back to replace the stale
//     ones by name.
//
// `synthed` (name → BrowserPodIP) seeds the synthesized set so a browser the
// boot pass brought up is skipped until its address changes. The closure
// mutates it in place and is not safe for concurrent use; the loop calls the
// refresher sequentially.
//
// A synthesize failure leaves that browser's recorded address unchanged, so
// the next turn retries and its previous tools stay in place meanwhile. It is
// returned when no browser synthesized in the pass, and logged otherwise so the
// loop still applies the tools that did. On
// success the previous tools' shared browser connection is closed: they are
// about to be replaced and would otherwise hold a connection to a pod that is
// gone.
//
// Only the address triggers re-synthesis. A BrowserToolbox edit that changes
// which sites are allowed reaches a running session at the gate, which is
// where it is enforced; the tools a runner has already built keep the site list
// and interaction mode they were built with.
func newBrowserToolRefresher(
	c client.Client,
	sessKey client.ObjectKey,
	synth browserSynth,
	synthed map[string]string,
	notify func(ctx context.Context, n *notice.Notice),
) func(ctx context.Context) (runner.ToolRefreshResult, error) {
	if synthed == nil {
		synthed = map[string]string{}
	}
	notified := map[string]string{}
	seeded := false
	// live holds the tools last handed to the loop per browser, so the
	// connection they share can be closed when they are replaced.
	live := map[string][]tool.Tool{}

	return func(ctx context.Context) (runner.ToolRefreshResult, error) {
		var sess spiceboxv1alpha1.AgentSession
		if err := c.Get(ctx, sessKey, &sess); err != nil {
			return runner.ToolRefreshResult{}, fmt.Errorf("browser refresh: get AgentSession: %w", err)
		}
		resolved := sess.Status.ResolvedBrowserToolboxes

		var res runner.ToolRefreshResult

		// Seed the reported set from the session on this process's first pass,
		// and re-advise the agent (not the user) about failures an earlier
		// process already reported: see newSidecarToolRefresher.
		var alreadyNotified []spiceboxv1alpha1.ResolvedBrowserToolbox
		if !seeded {
			for name, fp := range decodeNotifiedFailures(sess.Annotations[browserFailureReportedAnnotation]) {
				if _, ok := notified[name]; !ok {
					notified[name] = fp
				}
			}
			seeded = true
			for _, rt := range resolved {
				if failedBrowser(rt) && notified[rt.Name] == podFailureFingerprint(rt.PodFailure) {
					alreadyNotified = append(alreadyNotified, rt)
				}
			}
		}
		before := len(notified)

		changed := false
		for _, rt := range terminallyFailedBrowsers(notified, resolved) {
			notified[rt.Name] = podFailureFingerprint(rt.PodFailure)
			changed = true
			if notify != nil {
				notify(ctx, toolboxFailureNotice(rt.Name, rt.PodFailure))
			}
			res.Advisories = append(res.Advisories, toolboxFailureAdvisory(rt.Name, rt.PodFailure))
		}
		for _, rt := range alreadyNotified {
			res.Advisories = append(res.Advisories, toolboxFailureAdvisory(rt.Name, rt.PodFailure))
		}
		// Drop the record for a browser that is no longer failing, so a later
		// failure with an identical cause is reported again.
		for _, rt := range resolved {
			if !failedBrowser(rt) {
				delete(notified, rt.Name)
			}
		}
		if changed || len(notified) != before {
			// Best-effort: the in-memory map already suppresses repeats for this
			// process, so a failed patch costs one duplicate notice after the
			// next restart, never a swallowed report.
			if err := persistNotifiedFailures(ctx, c, sessKey, browserFailureReportedAnnotation, notified); err != nil {
				log.FromContext(ctx).Info("browser refresh: persist reported-failure annotation",
					"session", sessKey.String(), "err", err.Error())
			}
		}

		// A failed browser does not stop the pass: a sibling processed earlier
		// in it has already closed its old connection and recorded its new
		// address, so dropping its tools here would leave it broken for the
		// life of the runner. The failed one keeps its recorded address unset,
		// so the next pass retries it.
		var firstErr error
		for _, rt := range newlyReadyBrowsers(synthed, resolved) {
			built, err := synth(ctx, rt)
			if err != nil {
				err = fmt.Errorf("browser refresh: browser toolbox %q: %w", rt.Name, err)
				if firstErr == nil {
					firstErr = err
				} else {
					slog.Default().Info("browser refresh: synthesize failed; will retry next turn",
						"session", sessKey.String(), "browser", rt.Name, "err", err.Error())
				}
				continue
			}
			closeBrowserTools(ctx, sessKey, rt.Name, live[rt.Name])
			live[rt.Name] = built
			synthed[rt.Name] = rt.BrowserPodIP
			res.Added = append(res.Added, built...)
		}
		if firstErr != nil && len(res.Added) == 0 {
			return res, firstErr
		}
		if firstErr != nil {
			// Returning the error would make the loop discard the tools that
			// did synthesize; log it instead and hand those back.
			slog.Default().Info("browser refresh: synthesize failed; will retry next turn",
				"session", sessKey.String(), "err", firstErr.Error())
		}
		return res, nil
	}
}

// closeBrowserTools closes the browser connection a replaced set of tools
// shares. One toolbox's tools share one connection, so cancelling the first
// cancellable tool closes it for all of them.
func closeBrowserTools(ctx context.Context, sessKey client.ObjectKey, name string, tools []tool.Tool) {
	for _, t := range tools {
		cancellable, ok := t.(tool.Cancellable)
		if !ok {
			continue
		}
		if err := cancellable.Cancel(ctx); err != nil {
			slog.Default().Info("browser refresh: close replaced browser connection",
				"session", sessKey.String(), "browser", name, "err", err.Error())
		}
		return
	}
}

// chainToolRefreshers runs several refreshers as the loop's one ToolRefresher.
// Each keeps the contract it has when it runs alone: a refresher that errors
// still contributes its advisories and none of its tools (neither Added nor
// AppTools), and its error is
// logged here with the line the loop would have logged. The chain itself
// reports no error, so one refresher's transient failure cannot discard the
// tools another one built and has already recorded as synthesized.
func chainToolRefreshers(sessKey client.ObjectKey, refreshers ...func(ctx context.Context) (runner.ToolRefreshResult, error)) func(ctx context.Context) (runner.ToolRefreshResult, error) {
	return func(ctx context.Context) (runner.ToolRefreshResult, error) {
		var merged runner.ToolRefreshResult
		for _, refresh := range refreshers {
			res, err := refresh(ctx)
			merged.Advisories = append(merged.Advisories, res.Advisories...)
			if err != nil {
				slog.Default().Info("tool refresher errored; proceeding with existing tool set",
					"session", sessKey.String(), "err", err.Error())
				continue
			}
			merged.Added = append(merged.Added, res.Added...)
			merged.AppTools = append(merged.AppTools, res.AppTools...)
		}
		return merged, nil
	}
}
