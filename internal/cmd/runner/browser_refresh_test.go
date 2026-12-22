package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/notice"
)

func readyBrowser(name, ip string) spiceboxv1alpha1.ResolvedBrowserToolbox {
	return spiceboxv1alpha1.ResolvedBrowserToolbox{Name: name, Ref: name + "-ref", BrowserPodIP: ip, GatePort: 9223}
}

func failedBrowserPod(name, reason, message string) spiceboxv1alpha1.ResolvedBrowserToolbox {
	return spiceboxv1alpha1.ResolvedBrowserToolbox{
		Name: name, Ref: name + "-ref",
		PodFailure: &spiceboxv1alpha1.SidecarPodFailure{Reason: reason, Message: message},
	}
}

// refreshFakeTool is a named tool that records whether its connection was
// closed, standing in for one synthesized browser tool.
type refreshFakeTool struct {
	name      string
	cancelled *int
}

func (f refreshFakeTool) Name() string                 { return f.name }
func (f refreshFakeTool) Kind() tool.Kind              { return tool.KindMCP }
func (f refreshFakeTool) Description() string          { return "" }
func (f refreshFakeTool) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (f refreshFakeTool) Permission() authz.Permission { return authz.Permission{} }
func (f refreshFakeTool) PermissionVariants() []authz.PermissionVariant {
	return nil
}
func (f refreshFakeTool) Execute(context.Context, json.RawMessage, *tool.SessionContext) (tool.Result, error) {
	return tool.Result{}, nil
}
func (f refreshFakeTool) Cancel(context.Context) error { *f.cancelled++; return nil }

// browserSynthRecorder is a browserSynth that returns one fake tool per call
// and records the pod IPs it was asked to synthesize against.
type browserSynthRecorder struct {
	ips       []string
	cancelled int
	err       error
	// failFor fails only the named browsers, leaving the rest to succeed.
	failFor map[string]error
}

func (r *browserSynthRecorder) synth(_ context.Context, rt spiceboxv1alpha1.ResolvedBrowserToolbox) ([]tool.Tool, error) {
	if r.err != nil {
		return nil, r.err
	}
	if err := r.failFor[rt.Name]; err != nil {
		return nil, err
	}
	r.ips = append(r.ips, rt.BrowserPodIP)
	return []tool.Tool{refreshFakeTool{name: rt.Name + "_navigate", cancelled: &r.cancelled}}, nil
}

func browserSession(annotations map[string]string, resolved ...spiceboxv1alpha1.ResolvedBrowserToolbox) *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default", Annotations: annotations},
		Status:     spiceboxv1alpha1.AgentSessionStatus{ResolvedBrowserToolboxes: resolved},
	}
}

func browserRefreshClient(t *testing.T, sess *spiceboxv1alpha1.AgentSession) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(refreshScheme(t)).WithObjects(sess).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).Build()
}

// setResolvedBrowsers rewrites the session's resolved browser toolboxes, as the
// operator does when a pod's state changes.
func setResolvedBrowsers(t *testing.T, c client.Client, key client.ObjectKey, resolved ...spiceboxv1alpha1.ResolvedBrowserToolbox) {
	t.Helper()
	var sess spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(context.Background(), key, &sess))
	sess.Status.ResolvedBrowserToolboxes = resolved
	require.NoError(t, c.Status().Update(context.Background(), &sess))
}

func TestNewlyReadyBrowsers(t *testing.T) {
	cases := []struct {
		name     string
		prev     map[string]string
		resolved []spiceboxv1alpha1.ResolvedBrowserToolbox
		want     []string
	}{
		{
			name:     "ready and never synthesized: synthesize",
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{readyBrowser("web", "10.0.0.5")},
			want:     []string{"web"},
		},
		{
			name:     "ready and synthesized against the same IP: nothing to do",
			prev:     map[string]string{"web": "10.0.0.5"},
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{readyBrowser("web", "10.0.0.5")},
		},
		{
			name:     "pod recreated under a new IP: re-synthesize",
			prev:     map[string]string{"web": "10.0.0.5"},
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{readyBrowser("web", "10.0.0.9")},
			want:     []string{"web"},
		},
		{
			name:     "no IP yet: not ready",
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{readyBrowser("web", "")},
		},
		{
			name:     "failed pod with no IP: not ready",
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{failedBrowserPod("web", "CrashLoopBackOff", "boom")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, rt := range newlyReadyBrowsers(tc.prev, tc.resolved) {
				got = append(got, rt.Name)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestTerminallyFailedBrowsers(t *testing.T) {
	crashed := failedBrowserPod("web", "CrashLoopBackOff", "boom")
	staleFailureOnReadyPod := readyBrowser("web", "10.0.0.5")
	staleFailureOnReadyPod.PodFailure = crashed.PodFailure

	cases := []struct {
		name     string
		prev     map[string]string
		resolved []spiceboxv1alpha1.ResolvedBrowserToolbox
		want     int
	}{
		{name: "unreported failure: report", resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{crashed}, want: 1},
		{
			name:     "same failure already reported: suppress",
			prev:     map[string]string{"web": podFailureFingerprint(crashed.PodFailure)},
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{crashed},
		},
		{
			name:     "a different failure of the same browser: report",
			prev:     map[string]string{"web": "ImagePullBackOff|manifest unknown"},
			resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{crashed},
			want:     1,
		},
		{name: "healthy browser: nothing", resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{readyBrowser("web", "10.0.0.5")}},
		{name: "stale failure beside a reflected IP: nothing", resolved: []spiceboxv1alpha1.ResolvedBrowserToolbox{staleFailureOnReadyPod}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, terminallyFailedBrowsers(tc.prev, tc.resolved), tc.want)
		})
	}
}

// A browser pod recreated mid-session comes back under a new address. The
// tools must follow it, and the old ones' connection must be closed rather
// than left dialing an address nothing answers on.
func TestBrowserToolRefresher_ResynthesizesOnPodIPChangeAndClosesTheOldConnection(t *testing.T) {
	sess := browserSession(nil, readyBrowser("web", "10.0.0.5"))
	c := browserRefreshClient(t, sess)
	key := client.ObjectKeyFromObject(sess)
	rec := &browserSynthRecorder{}

	// The boot pass has not synthesized anything, so the first pass does.
	refresh := newBrowserToolRefresher(c, key, rec.synth, nil, nil)

	res, err := refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Added, 1, "a Ready browser boot did not synthesize is picked up")
	assert.Equal(t, "web_navigate", res.Added[0].Name())

	res, err = refresh(context.Background())
	require.NoError(t, err)
	assert.Empty(t, res.Added, "an unchanged pod is not re-synthesized")

	setResolvedBrowsers(t, c, key, readyBrowser("web", "10.0.0.9"))
	res, err = refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Added, 1, "a recreated pod's tools replace the stale ones by name")
	assert.Equal(t, []string{"10.0.0.5", "10.0.0.9"}, rec.ips)
	assert.Equal(t, 1, rec.cancelled, "the replaced tools' browser connection is closed exactly once")
}

func TestBrowserToolRefresher_BootSynthesizedBrowserIsSkippedUntilItsIPChanges(t *testing.T) {
	sess := browserSession(nil, readyBrowser("web", "10.0.0.5"))
	c := browserRefreshClient(t, sess)
	rec := &browserSynthRecorder{}

	refresh := newBrowserToolRefresher(c, client.ObjectKeyFromObject(sess), rec.synth, map[string]string{"web": "10.0.0.5"}, nil)

	res, err := refresh(context.Background())
	require.NoError(t, err)
	assert.Empty(t, res.Added)
	assert.Empty(t, rec.ips, "boot already built these tools against this pod")
}

// A synthesize failure must leave the recorded address alone so the next turn
// retries, and must not close the tools still in use.
func TestBrowserToolRefresher_SynthFailureIsReturnedAndRetried(t *testing.T) {
	sess := browserSession(nil, readyBrowser("web", "10.0.0.5"))
	c := browserRefreshClient(t, sess)
	rec := &browserSynthRecorder{err: errors.New("get token secret: not found")}

	refresh := newBrowserToolRefresher(c, client.ObjectKeyFromObject(sess), rec.synth, nil, nil)

	res, err := refresh(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), `browser toolbox "web"`)
	assert.Empty(t, res.Added)

	rec.err = nil
	res, err = refresh(context.Background())
	require.NoError(t, err)
	assert.Len(t, res.Added, 1, "the next pass retries a browser that failed to synthesize")
	assert.Zero(t, rec.cancelled, "nothing was replaced, so nothing is closed")
}

// Two browser pods move at once (a node drain) and only the second fails to
// synthesize. The first one's new tools must still reach the loop, and only
// the failed one is retried on the next pass.
func TestBrowserToolRefresher_PartialSynthFailureStillAppliesTheSuccessfulBrowser(t *testing.T) {
	sess := browserSession(nil, readyBrowser("a", "10.0.0.5"), readyBrowser("b", "10.0.0.6"))
	c := browserRefreshClient(t, sess)
	key := client.ObjectKeyFromObject(sess)
	rec := &browserSynthRecorder{}

	refresh := newBrowserToolRefresher(c, key, rec.synth, map[string]string{"a": "10.0.0.5", "b": "10.0.0.6"}, nil)

	setResolvedBrowsers(t, c, key, readyBrowser("a", "10.0.1.5"), readyBrowser("b", "10.0.1.6"))
	rec.failFor = map[string]error{"b": errors.New("get token secret: transient")}
	res, err := refresh(context.Background())
	require.NoError(t, err, "a sibling's failure must not discard the tools that did synthesize")
	require.Len(t, res.Added, 1)
	assert.Equal(t, "a_navigate", res.Added[0].Name())

	rec.failFor = nil
	res, err = refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Added, 1, "only the browser that failed is retried")
	assert.Equal(t, "b_navigate", res.Added[0].Name())
	assert.Equal(t, []string{"10.0.1.5", "10.0.1.6"}, rec.ips)
}

// A browser pod the operator recorded as failed never gets an address, so this
// is the only place the agent and the user are ever told.
func TestBrowserToolRefresher_PodFailureNotifiesOnceAndAdvises(t *testing.T) {
	sess := browserSession(nil, failedBrowserPod("web", "CrashLoopBackOff", "chromium exited"))
	c := browserRefreshClient(t, sess)
	key := client.ObjectKeyFromObject(sess)
	rec := &browserSynthRecorder{}
	var notices []*notice.Notice
	notify := func(_ context.Context, n *notice.Notice) { notices = append(notices, n) }

	refresh := newBrowserToolRefresher(c, key, rec.synth, nil, notify)

	res, err := refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Advisories, 1, "the agent is told the browser is gone")
	assert.Contains(t, res.Advisories[0], `"web"`)
	assert.Contains(t, res.Advisories[0], "chromium exited", "the advisory carries the cause")
	assert.Contains(t, res.Advisories[0], "untrusted-tool-output", "the pod's own log tail is enveloped, never bare")
	require.Len(t, notices, 1, "the user is told once")
	assert.Empty(t, res.Added)

	res, err = refresh(context.Background())
	require.NoError(t, err)
	assert.Empty(t, res.Advisories, "the same failure is not repeated every turn")
	assert.Len(t, notices, 1)

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, c.Get(context.Background(), key, &got))
	assert.Equal(t,
		map[string]string{"web": podFailureFingerprint(sess.Status.ResolvedBrowserToolboxes[0].PodFailure)},
		decodeNotifiedFailures(got.Annotations[browserFailureReportedAnnotation]),
		"the report is recorded on the session so a restarted runner does not repeat it")
	assert.Empty(t, got.Annotations[sidecarFailureReportedAnnotation], "the sidecar refresher's own record is left alone")
}

func TestBrowserToolRefresher_RestartedRunnerReAdvisesAgentWithoutReNotifying(t *testing.T) {
	failed := failedBrowserPod("web", "CrashLoopBackOff", "boom")
	reported, err := json.Marshal(map[string]string{"web": podFailureFingerprint(failed.PodFailure)})
	require.NoError(t, err)
	sess := browserSession(map[string]string{browserFailureReportedAnnotation: string(reported)}, failed)
	c := browserRefreshClient(t, sess)
	rec := &browserSynthRecorder{}
	var notices []*notice.Notice
	notify := func(_ context.Context, n *notice.Notice) { notices = append(notices, n) }

	refresh := newBrowserToolRefresher(c, client.ObjectKeyFromObject(sess), rec.synth, nil, notify)

	res, err := refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Advisories, 1, "the fresh process's agent must be told the browser is gone")
	assert.Empty(t, notices, "the user already saw this failure; it must not be re-notified")

	res, err = refresh(context.Background())
	require.NoError(t, err)
	assert.Empty(t, res.Advisories, "the re-advisory is once per process, not once per turn")
}

// A browser that recovers is synthesized, and a later failure with the very
// same cause is reported again rather than suppressed by the healed one.
func TestBrowserToolRefresher_RecoveredBrowserSynthesizesAndCanReFail(t *testing.T) {
	failed := failedBrowserPod("web", "CrashLoopBackOff", "boom")
	sess := browserSession(nil, failed)
	c := browserRefreshClient(t, sess)
	key := client.ObjectKeyFromObject(sess)
	rec := &browserSynthRecorder{}
	var notices []*notice.Notice
	notify := func(_ context.Context, n *notice.Notice) { notices = append(notices, n) }

	refresh := newBrowserToolRefresher(c, key, rec.synth, nil, notify)

	_, err := refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, notices, 1)

	setResolvedBrowsers(t, c, key, readyBrowser("web", "10.0.0.5"))
	res, err := refresh(context.Background())
	require.NoError(t, err)
	assert.Len(t, res.Added, 1, "the recovered browser's tools are synthesized")
	assert.Empty(t, res.Advisories)

	setResolvedBrowsers(t, c, key, failed)
	res, err = refresh(context.Background())
	require.NoError(t, err)
	assert.Len(t, res.Advisories, 1, "a later failure is reported again")
	assert.Len(t, notices, 2)
}

// One refresher's transient failure must not discard the tools another built:
// each records what it synthesized, so a dropped result would never be rebuilt.
func TestChainToolRefreshers_AFailingRefresherKeepsItsAdvisoriesAndDoesNotDiscardTheOthersTools(t *testing.T) {
	var cancelled int
	failing := func(context.Context) (runner.ToolRefreshResult, error) {
		return runner.ToolRefreshResult{
			Added:      []tool.Tool{refreshFakeTool{name: "half_built", cancelled: &cancelled}},
			Advisories: []string{"sidecar gone"},
		}, errors.New("probe failed")
	}
	working := func(context.Context) (runner.ToolRefreshResult, error) {
		return runner.ToolRefreshResult{
			Added:      []tool.Tool{refreshFakeTool{name: "web_navigate", cancelled: &cancelled}},
			Advisories: []string{"browser note"},
		}, nil
	}

	res, err := chainToolRefreshers(client.ObjectKey{Namespace: "default", Name: "s1"}, failing, working)(context.Background())

	require.NoError(t, err, "the chain logs a member's failure and reports none itself")
	assert.Equal(t, []string{"sidecar gone", "browser note"}, res.Advisories)
	require.Len(t, res.Added, 1, "a failed member contributes no tools, as it would alone")
	assert.Equal(t, "web_navigate", res.Added[0].Name())
}

// TestChainToolRefreshers_KeepsAppTools pins that the chain carries a member's
// widget-callable AppTools through, not only its Added tools. Dropping them
// leaves widgets calling a replaced sidecar's old pod.
func TestChainToolRefreshers_KeepsAppTools(t *testing.T) {
	var cancelled int
	withApp := func(context.Context) (runner.ToolRefreshResult, error) {
		return runner.ToolRefreshResult{
			Added:    []tool.Tool{refreshFakeTool{name: "sidecar_tool", cancelled: &cancelled}},
			AppTools: []tool.Tool{refreshFakeTool{name: "sidecar_widget_tool", cancelled: &cancelled}},
		}, nil
	}
	empty := func(context.Context) (runner.ToolRefreshResult, error) {
		return runner.ToolRefreshResult{}, nil
	}

	res, err := chainToolRefreshers(client.ObjectKey{Namespace: "default", Name: "s1"}, withApp, empty)(context.Background())

	require.NoError(t, err)
	require.Len(t, res.Added, 1)
	assert.Equal(t, "sidecar_tool", res.Added[0].Name())
	require.Len(t, res.AppTools, 1, "the refreshed app tools survive the chain")
	assert.Equal(t, "sidecar_widget_tool", res.AppTools[0].Name())
}
