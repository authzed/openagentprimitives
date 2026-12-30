package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github/checkruns"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/credkind/githubapp"
)

func TestWorkflowRevalidationRejectsChangedChannelAndNewAttempt(t *testing.T) {
	for _, change := range []string{"channel", "attempt", "class", "channel and attempt"} {
		t.Run(change, func(t *testing.T) {
			attempt := 1
			p := gateHTTPProvider(t, []int{7}, func(workflow string, _ int) []map[string]any {
				return []map[string]any{gateHTTPRun(17, attempt, "completed", "success", workflow)}
			})
			ch := gateHTTPChannel()
			ch.Name = "input"
			ch.Namespace = "default"
			ch.Generation = 1
			ch.UID = "channel-identity"
			ch.Spec.AgentClass = "worker"
			class := &api.AgentClass{}
			class.Name = "worker"
			class.Namespace = "default"
			class.Generation = 3
			class.UID = "class-identity"
			ready, err := admitWorkflow(context.Background(), ch, gateHTTPBody(t, gateHTTPRun(17, 1, "completed", "success", ".github/workflows/test.yml")), p, workflowClassIdentity{Generation: 3, UID: "class-identity"})
			require.NoError(t, err)
			require.Len(t, ready.Ready, 1)
			binding := &api.ChannelBinding{Key: ready.Ready[0].ChannelKey, External: ready.Ready[0].External}
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ch, class).Build()
			require.NoError(t, revalidateWorkflowCohort(context.Background(), c, client.ObjectKeyFromObject(ch), binding, p), "unchanged cohort is publishable")
			switch change {
			case "channel":
				ch.Generation = 2
				require.NoError(t, c.Update(context.Background(), ch))
			case "class":
				class.Generation = 4
				require.NoError(t, c.Update(context.Background(), class))
			case "attempt":
				attempt = 2
			default:
				ch.Generation = 2
				require.NoError(t, c.Update(context.Background(), ch))
				attempt = 2
			}
			err = revalidateWorkflowCohort(context.Background(), c, client.ObjectKeyFromObject(ch), binding, p)
			require.ErrorIs(t, err, errCohortSuperseded, "superseded cohort must not publish, and says it was superseded")
			if change == "channel" || change == "class" {
				assert.ErrorIs(t, err, errCohortConfigChanged, "only the configuration moved: the same CI evidence would be admitted again")
			} else {
				assert.NotErrorIs(t, err, errCohortConfigChanged, "the CI evidence moved too, so a rerun under new config is not what is owed")
			}
		})
	}
}

type revalidationMinter struct{}

func (revalidationMinter) Mint(context.Context, githubapp.MintRequest) (githubapp.MintedToken, error) {
	return githubapp.MintedToken{}, nil
}
func TestTriggerConclusionRefusesStaleReportAndAllowsNeutralClosure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outcome   channelkinds.TriggerOutcome
		url       string
		optional  bool
		transient bool
		allowed   bool
	}{
		{name: "superseded, report: refused", outcome: channelkinds.TriggerOutcomeClean},
		{name: "superseded, neutral with a named report link: refused", outcome: channelkinds.TriggerOutcomeCouldNotFinish, url: "https://reports.invalid/report"},
		{name: "superseded, neutral without report: closed", outcome: channelkinds.TriggerOutcomeCouldNotFinish, allowed: true},
		{name: "superseded, neutral with a framework-filled link: closed without the link", outcome: channelkinds.TriggerOutcomeCouldNotFinish, url: "https://reports.invalid/report", optional: true, allowed: true},
		{name: "superseded, report with a framework-filled link: still refused", outcome: channelkinds.TriggerOutcomeClean, url: "https://reports.invalid/report", optional: true},
		{name: "revalidation failed transiently, neutral: refused as unverified, not superseded", outcome: channelkinds.TriggerOutcomeCouldNotFinish, transient: true},
		{name: "revalidation failed transiently, report: refused as unverified, not superseded", outcome: channelkinds.TriggerOutcomeClean, transient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			checked := false
			var written map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"total_count":1,"check_runs":[{"id":1,"name":"check","external_id":"workflow-cohort:cohort","head_sha":"source","status":"in_progress"}]}`)
				} else {
					writes++
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&written))
					fmt.Fprint(w, `{"id":1}`)
				}
			}))
			defer server.Close()
			surface := &checkRunSurface{repo: checkruns.Repo{Owner: "synthetic", Name: "unit"}, number: 7, name: "check", revision: "source", cohort: "cohort", minter: revalidationMinter{}, api: checkruns.New(checkruns.WithBaseURL(server.URL)), revalidate: func(context.Context, string) error {
				checked = true
				if tc.transient {
					return fmt.Errorf("github readiness HTTP 502")
				}
				return fmt.Errorf("%w: test", errCohortSuperseded)
			}}
			err := surface.Conclude(context.Background(), channelkinds.TriggerConclusion{Outcome: tc.outcome, Summary: "Synthetic result", DetailsURL: tc.url, DetailsURLOptional: tc.optional})
			require.True(t, checked)
			if tc.allowed {
				require.NoError(t, err)
				assert.Equal(t, 1, writes)
				assert.Empty(t, written["details_url"], "a superseded closure publishes no link")
				return
			}
			require.Error(t, err)
			assert.Zero(t, writes)
			if tc.transient {
				assert.NotContains(t, err.Error(), "no longer current")
				assert.Contains(t, err.Error(), "could not verify")
			} else {
				assert.Contains(t, err.Error(), "no longer current")
			}
		})
	}
}

// A cohort's check run is held to the same rule as a pull request's: a round
// that could not finish never replaces a completed result that blocks a
// required check. Superseded or not, closing the claim must not turn a red
// run neutral, so the refusal comes back as the kept answer and nothing is
// written.
func TestTriggerConclusion_SupersededCohortStillKeepsABlockingResult(t *testing.T) {
	for _, tc := range []struct {
		name       string
		supersede  bool
		conclusion string
		wantKept   bool
	}{
		{name: "current cohort over problems_found: kept, nothing written", conclusion: "action_required", wantKept: true},
		{name: "superseded cohort over problems_found: kept, nothing written", supersede: true, conclusion: "action_required", wantKept: true},
		{name: "superseded cohort over a passing result: closed as could_not_finish", supersede: true, conclusion: "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":1,"name":"check","external_id":"workflow-cohort:cohort","head_sha":"source","status":"completed","conclusion":%q}]}`, tc.conclusion)
					return
				}
				writes++
				fmt.Fprint(w, `{"id":1}`)
			}))
			defer server.Close()
			surface := &checkRunSurface{
				repo: checkruns.Repo{Owner: "synthetic", Name: "unit"}, number: 7, name: "check",
				revision: "source", cohort: "cohort", minter: revalidationMinter{},
				api: checkruns.New(checkruns.WithBaseURL(server.URL)),
				revalidate: func(context.Context, string) error {
					if tc.supersede {
						return fmt.Errorf("%w: test", errCohortSuperseded)
					}
					return nil
				},
			}
			err := surface.Conclude(context.Background(), channelkinds.TriggerConclusion{
				Outcome: channelkinds.TriggerOutcomeCouldNotFinish, Summary: "Synthetic result",
			})
			if !tc.wantKept {
				require.NoError(t, err)
				assert.Equal(t, 1, writes)
				return
			}
			var kept *channelkinds.TriggerAnswerKeptError
			require.ErrorAs(t, err, &kept)
			assert.Equal(t, channelkinds.TriggerOutcomeProblemsFound, kept.Kept)
			assert.Zero(t, writes, "a kept answer writes nothing to the provider")
		})
	}
}

// A binding that names a cohort in one place and not the other is refused
// rather than read as a pull-request binding, which would address the head
// commit's run: another session's.
func TestTriggerSurface_PartialCohortBindingIsRefused(t *testing.T) {
	cohort, revision := fmt.Sprintf("%064d", 1), fmt.Sprintf("%040d", 2)
	ch := gateHTTPChannel()
	ch.Name, ch.Namespace = "input", "default"
	secrets := channelkinds.WebhookSecrets{Data: map[string][]byte{
		"app-id": []byte("1"), "installation-id": []byte("1"), "private-key": []byte("unused: nothing is minted before a call"),
	}}
	for _, tc := range []struct {
		name     string
		key      string
		external map[string]string
		wantErr  bool
	}{
		{name: "no cohort anywhere: a pull-request binding", key: "pr:synthetic/unit#7"},
		{name: "cohort in key and external, with revision: bound", key: "pr:synthetic/unit#7@" + cohort,
			external: map[string]string{"trigger_cohort": cohort, "trigger_revision": revision}},
		{name: "cohort in key only: refused", key: "pr:synthetic/unit#7@" + cohort, wantErr: true},
		{name: "cohort in external only: refused", key: "pr:synthetic/unit#7",
			external: map[string]string{"trigger_cohort": cohort, "trigger_revision": revision}, wantErr: true},
		{name: "key and external disagree: refused", key: "pr:synthetic/unit#7@" + cohort,
			external: map[string]string{"trigger_cohort": fmt.Sprintf("%064d", 3), "trigger_revision": revision}, wantErr: true},
		{name: "cohort without a revision: refused", key: "pr:synthetic/unit#7@" + cohort,
			external: map[string]string{"trigger_cohort": cohort}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Kind{}.TriggerSurface(ch, &api.ChannelBinding{Key: tc.key, External: tc.external}, secrets, channelkinds.TriggerStatusOptions{})
			if tc.wantErr {
				require.ErrorContains(t, err, "CI-cohort binding")
				return
			}
			require.NoError(t, err)
		})
	}
}

// A provider failure during revalidation says nothing about whether the cohort
// is current, so it is not reported as supersession.
func TestWorkflowRevalidationProviderFailureIsNotSupersession(t *testing.T) {
	p := gateHTTPProvider(t, []int{7}, func(workflow string, _ int) []map[string]any {
		return []map[string]any{gateHTTPRun(17, 1, "completed", "success", workflow)}
	})
	ch := gateHTTPChannel()
	ch.Name, ch.Namespace, ch.Generation, ch.UID = "input", "default", 1, "channel-identity"
	ready, err := admitWorkflow(context.Background(), ch, gateHTTPBody(t, gateHTTPRun(17, 1, "completed", "success", ".github/workflows/test.yml")), p)
	require.NoError(t, err)
	require.Len(t, ready.Ready, 1)
	binding := &api.ChannelBinding{Key: ready.Ready[0].ChannelKey, External: ready.Ready[0].External}
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ch).Build()

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer failing.Close()
	p.baseURL = failing.URL
	err = revalidateWorkflowCohort(context.Background(), c, client.ObjectKeyFromObject(ch), binding, p)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errCohortSuperseded)
}

// A cohort superseded only by a Channel or AgentClass edit is closed visibly:
// action_required, saying to rerun CI, rather than left in progress. A
// verdict is still not published under the old configuration, and a blocking
// result already on the run is kept.
func TestTriggerConclusion_ConfigChangeClosesCheckAskingForRerun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outcome   channelkinds.TriggerOutcome
		existing  string
		namedLink bool
		wantErr   bool
		wantWrite bool
		wantKept  channelkinds.TriggerOutcome
	}{
		{name: "verdict: not published, run closed asking for a rerun, error says so", outcome: channelkinds.TriggerOutcomeClean, existing: `"status":"in_progress"`, wantErr: true, wantWrite: true},
		{name: "could_not_finish: run closed asking for a rerun", outcome: channelkinds.TriggerOutcomeCouldNotFinish, existing: `"status":"in_progress"`, wantWrite: true},
		{name: "could_not_finish with a named report link: refused, nothing written", outcome: channelkinds.TriggerOutcomeCouldNotFinish, existing: `"status":"in_progress"`, namedLink: true, wantErr: true},
		{name: "blocking result already on the run: kept, nothing written", outcome: channelkinds.TriggerOutcomeCouldNotFinish, existing: `"status":"completed","conclusion":"action_required"`, wantErr: true, wantKept: channelkinds.TriggerOutcomeProblemsFound},
		{name: "earlier config-change closure on the run: kept and read as could_not_finish, not findings", outcome: channelkinds.TriggerOutcomeCouldNotFinish, existing: `"status":"completed","conclusion":"action_required","output":{"title":"` + configChangedTitle + `"}`, wantErr: true, wantKept: channelkinds.TriggerOutcomeCouldNotFinish},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var written map[string]any
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":1,"name":"check","external_id":"workflow-cohort:cohort","head_sha":"source",%s}]}`, tc.existing)
					return
				}
				writes++
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&written))
				fmt.Fprint(w, `{"id":1}`)
			}))
			defer server.Close()
			surface := &checkRunSurface{repo: checkruns.Repo{Owner: "synthetic", Name: "unit"}, number: 7, name: "check", revision: "source", cohort: "cohort", minter: revalidationMinter{}, api: checkruns.New(checkruns.WithBaseURL(server.URL)),
				revalidate: func(context.Context, string) error { return fmt.Errorf("%w (test)", errCohortConfigChanged) }}
			err := surface.Conclude(context.Background(), channelkinds.TriggerConclusion{Outcome: tc.outcome, Summary: "Synthetic result", DetailsURL: "https://reports.invalid/report", DetailsURLOptional: !tc.namedLink})
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if !tc.wantWrite {
				assert.Zero(t, writes)
				var kept *channelkinds.TriggerAnswerKeptError
				if tc.wantKept == "" {
					assert.False(t, errors.As(err, &kept), "a refusal is not an answer: the caller retries without the link")
					assert.Contains(t, err.Error(), "without the link")
					return
				}
				require.ErrorAs(t, err, &kept, "a kept result is reported as answered, so the operator stops retrying")
				assert.Equal(t, tc.wantKept, kept.Kept)
				return
			}
			require.Equal(t, 1, writes)
			assert.Equal(t, "action_required", written["conclusion"])
			output, _ := written["output"].(map[string]any)
			assert.Equal(t, configChangedTitle, output["title"])
			assert.Empty(t, written["details_url"])
			if tc.wantErr {
				assert.Contains(t, err.Error(), "not published")
			}
		})
	}
}

// The queued notice a draft's admission left, tagged with the cohort, is the
// run that cohort's review claims once the pull request is ready: it is
// adopted and moved to in progress, not duplicated.
func TestCohortClaimAdoptsTheWaitingNotice(t *testing.T) {
	var methods []string
	var written map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"total_count":1,"check_runs":[{"id":5,"name":"check","external_id":"workflow-cohort:cohort","head_sha":"source","status":"queued"}]}`)
			return
		}
		methods = append(methods, r.Method+" "+r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&written))
		fmt.Fprint(w, `{"id":5}`)
	}))
	defer server.Close()
	surface := &checkRunSurface{repo: checkruns.Repo{Owner: "synthetic", Name: "unit"}, number: 7, name: "check", revision: "source", cohort: "cohort", minter: revalidationMinter{}, api: checkruns.New(checkruns.WithBaseURL(server.URL))}
	claim, err := surface.Claim(context.Background())
	require.NoError(t, err)
	assert.False(t, claim.Concluded)
	assert.Equal(t, []string{"PATCH /repos/synthetic/unit/check-runs/5"}, methods, "the waiting notice is adopted, never a second run created")
	assert.Equal(t, "in_progress", written["status"])
}

// Converting a pull request to draft during its review does not change the
// cohort, so revalidation still finds it current and the verdict publishes.
func TestWorkflowRevalidationDraftIsNotSupersession(t *testing.T) {
	ch, f, body := draftGate(t, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	ch.Name, ch.Namespace, ch.Generation, ch.UID = "input", "default", 1, "channel-identity"
	f.prs[0].PullRequest.Draft = false
	ready, err := admitWorkflow(context.Background(), ch, body, f)
	require.NoError(t, err)
	require.Len(t, ready.Ready, 1)
	binding := &api.ChannelBinding{Key: ready.Ready[0].ChannelKey, External: ready.Ready[0].External}
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ch).Build()

	f.prs[0].PullRequest.Draft = true
	assert.NoError(t, revalidateWorkflowCohort(context.Background(), c, client.ObjectKeyFromObject(ch), binding, f))
	var stored api.Channel
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ch), &stored))
	assert.Nil(t, stored.Spec.GitHub.SkipDrafts, "only revalidation's own copy has draft holding turned off")
}

// A run closed action_required only to keep a required check blocked (a
// configuration-change or draft-wait closure) reads back as could_not_finish,
// not as findings, when a later delivery claims it.
func TestCohortClaimReadsABlockingClosureAsCouldNotFinish(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
		want  channelkinds.TriggerOutcome
	}{
		{name: "config-change closure: could_not_finish", title: configChangedTitle, want: channelkinds.TriggerOutcomeCouldNotFinish},
		{name: "draft-wait closure: could_not_finish", title: draftClosedTitle, want: channelkinds.TriggerOutcomeCouldNotFinish},
		{name: "pull-request-changed closure: could_not_finish", title: noticeNotStartedTitle, want: channelkinds.TriggerOutcomeCouldNotFinish},
		{name: "findings: problems_found", title: titleFor(channelkinds.TriggerOutcomeProblemsFound), want: channelkinds.TriggerOutcomeProblemsFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":5,"name":"check","external_id":"workflow-cohort:cohort","head_sha":"source","status":"completed","conclusion":"action_required","output":{"title":%q}}]}`, tc.title)
					return
				}
				t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
			}))
			defer server.Close()
			surface := &checkRunSurface{repo: checkruns.Repo{Owner: "synthetic", Name: "unit"}, number: 7, name: "check", revision: "source", cohort: "cohort", minter: revalidationMinter{}, api: checkruns.New(checkruns.WithBaseURL(server.URL))}
			claim, err := surface.Claim(context.Background())
			require.NoError(t, err)
			assert.True(t, claim.Concluded)
			assert.Equal(t, tc.want, claim.Outcome)

			err = surface.Conclude(context.Background(), channelkinds.TriggerConclusion{Outcome: channelkinds.TriggerOutcomeCouldNotFinish, Summary: "Synthetic result"})
			var kept *channelkinds.TriggerAnswerKeptError
			require.ErrorAs(t, err, &kept, "could_not_finish still does not overwrite a blocking result")
			assert.Equal(t, tc.want, kept.Kept)
		})
	}
}
