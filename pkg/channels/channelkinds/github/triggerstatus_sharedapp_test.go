package github_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github"
)

// Install refuses to point one GitHub App at two Channels, but one commit can
// still carry a pull-request review's run and a workflow cohort's run under
// the same App slug: a Channel whose trigger was switched from one kind to the
// other, or an App moved to a new Channel, leaves its earlier runs behind. On
// such a commit the name cannot say whose a run is. These cases pin that each
// kind of session finds, adopts, concludes and protects only its own run,
// whichever of the two was filed first.

// The ids are fixed per owner so a case reads at a glance: a write to
// /check-runs/10 touched the pull request's run, one to /check-runs/50 the
// workflow cohort's.
const (
	sharedPRRunID     = 10
	sharedCohortRunID = 50
)

var sharedCohort = strings.Repeat("c", 64)

// cohortMarker is the external id a workflow cohort's run carries. Spelled
// out here rather than read from the package: it is written to the provider
// and read back by a later process, so the spelling is a contract, and a test
// that derived it would follow a change that orphans every run already filed.
func cohortMarker(cohort string) string { return "workflow-cohort:" + cohort }

func prRun(status, conclusion string) map[string]any {
	run := map[string]any{"id": sharedPRRunID, "name": fxAppSlug, "head_sha": fxHeadSHA, "status": status}
	if conclusion != "" {
		// A concluded pull-request run records the commit it answered for.
		run["conclusion"], run["external_id"] = conclusion, fxHeadSHA
	}
	return run
}

func cohortRun(status, conclusion string) map[string]any {
	run := map[string]any{"id": sharedCohortRunID, "name": fxAppSlug, "head_sha": fxHeadSHA,
		"status": status, "external_id": cohortMarker(sharedCohort)}
	if conclusion != "" {
		run["conclusion"] = conclusion
	}
	return run
}

// cohortSurface is the workflow-started session's surface for sharedCohort,
// pinned to the same commit the pull request's head is at.
func cohortSurface(t *testing.T, g *fakeGitHub) channelkinds.TriggerSurface {
	t.Helper()
	b := fixtureBinding()
	b.Key += "@" + sharedCohort
	b.External = map[string]string{"trigger_revision": fxHeadSHA, "trigger_cohort": sharedCohort}
	s, err := github.Kind{}.TriggerSurface(fixtureChannel(), b, fixtureSecrets(t),
		channelkinds.TriggerStatusOptions{ProviderAPIBaseURL: g.srv.URL})
	require.NoError(t, err)
	return s
}

// patched returns the ids of the runs a case updated, in order.
func patched(g *fakeGitHub) []string {
	var ids []string
	for _, w := range g.writes() {
		if w.Method == http.MethodPatch {
			ids = append(ids, w.Path[strings.LastIndex(w.Path, "/")+1:])
		}
	}
	return ids
}

func created(g *fakeGitHub) []recordedRequest {
	var out []recordedRequest
	for _, w := range g.writes() {
		if w.Method == http.MethodPost {
			out = append(out, w)
		}
	}
	return out
}

func TestSharedApp_ClaimFindsOnlyItsOwnKindOfRun(t *testing.T) {
	cases := []struct {
		name     string
		surface  func(*testing.T, *fakeGitHub) channelkinds.TriggerSurface
		existing []map[string]any
		// wantConcluded / wantOutcome: what Claim reports is already answered.
		wantConcluded bool
		wantOutcome   channelkinds.TriggerOutcome
		// wantCreateMarker: "" for no create, "none" for a create with no
		// external id, otherwise the external id the create must carry.
		wantCreateMarker string
		wantPatched      []string
	}{
		{
			name:             "pull request arrives after the workflow's run is open: opens its own, unmarked",
			surface:          newSurface,
			existing:         []map[string]any{cohortRun("in_progress", "")},
			wantCreateMarker: "none",
		},
		{
			name:             "pull request arrives after the workflow's run concluded: that answer is not its answer",
			surface:          newSurface,
			existing:         []map[string]any{cohortRun("completed", "success")},
			wantCreateMarker: "none",
		},
		{
			name:     "pull request's claim is open and a workflow run was filed after it: finds its own, opens nothing",
			surface:  newSurface,
			existing: []map[string]any{prRun("in_progress", ""), cohortRun("completed", "success")},
		},
		{
			name:          "pull request already answered, workflow run filed after: reports its own answer",
			surface:       newSurface,
			existing:      []map[string]any{prRun("completed", "action_required"), cohortRun("completed", "success")},
			wantConcluded: true, wantOutcome: channelkinds.TriggerOutcomeProblemsFound,
		},
		{
			name:             "workflow arrives after the pull request's run is open: opens its own, marked",
			surface:          cohortSurface,
			existing:         []map[string]any{prRun("in_progress", "")},
			wantCreateMarker: cohortMarker(sharedCohort),
		},
		{
			name:             "workflow arrives after the pull request's run concluded: that answer is not its answer",
			surface:          cohortSurface,
			existing:         []map[string]any{prRun("completed", "action_required")},
			wantCreateMarker: cohortMarker(sharedCohort),
		},
		{
			name:     "workflow's claim is open beside the pull request's: finds its own, opens nothing",
			surface:  cohortSurface,
			existing: []map[string]any{cohortRun("in_progress", ""), prRun("in_progress", "")},
		},
		{
			name:    "a queued deferral notice is the pull request's: the workflow does not adopt it",
			surface: cohortSurface,
			existing: []map[string]any{
				{"id": sharedPRRunID, "name": fxAppSlug, "head_sha": fxHeadSHA, "status": "queued"},
			},
			wantCreateMarker: cohortMarker(sharedCohort),
		},
		{
			name:             "a queued run carrying a cohort marker is not a deferral notice: the pull request does not adopt it",
			surface:          newSurface,
			existing:         []map[string]any{cohortRun("queued", "")},
			wantCreateMarker: "none",
		},
		{
			name:    "the pull request still adopts its own queued deferral notice beside a workflow run",
			surface: newSurface,
			existing: []map[string]any{
				{"id": sharedPRRunID, "name": fxAppSlug, "head_sha": fxHeadSHA, "status": "queued"},
				cohortRun("completed", "success"),
			},
			wantPatched: []string{"10"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.existing = tc.existing
			claim, err := tc.surface(t, g).Claim(context.Background())
			require.NoError(t, err)

			assert.Equal(t, tc.wantConcluded, claim.Concluded)
			if tc.wantConcluded {
				assert.Equal(t, tc.wantOutcome, claim.Outcome)
			}
			creates := created(g)
			if tc.wantCreateMarker == "" {
				assert.Empty(t, creates, "its own run exists; a second would strand one of them")
			} else if assert.Len(t, creates, 1, "the other kind's run is not a claim for this session") {
				got, _ := creates[0].Body["external_id"].(string)
				want := tc.wantCreateMarker
				if want == "none" {
					want = ""
				}
				assert.Equal(t, want, got, "a run is marked as a cohort's at creation or never")
			}
			assert.Equal(t, tc.wantPatched, patched(g))
		})
	}
}

func TestSharedApp_ConcludeWritesAndProtectsOnlyItsOwnRun(t *testing.T) {
	cases := []struct {
		name        string
		surface     func(*testing.T, *fakeGitHub) channelkinds.TriggerSurface
		existing    []map[string]any
		outcome     channelkinds.TriggerOutcome
		wantKept    bool
		wantPatched []string
	}{
		{
			name:        "re-review from the thread replaces the pull request's result, not the workflow's",
			surface:     newSurface,
			existing:    []map[string]any{prRun("completed", "action_required"), cohortRun("completed", "success")},
			outcome:     channelkinds.TriggerOutcomeClean,
			wantPatched: []string{"10"},
		},
		{
			name:        "re-review with the runs listed in the other order: still the pull request's",
			surface:     newSurface,
			existing:    []map[string]any{cohortRun("completed", "success"), prRun("completed", "action_required")},
			outcome:     channelkinds.TriggerOutcomeClean,
			wantPatched: []string{"10"},
		},
		{
			name:        "workflow concludes its own run beside a finished pull-request review",
			surface:     cohortSurface,
			existing:    []map[string]any{prRun("completed", "success"), cohortRun("in_progress", "")},
			outcome:     channelkinds.TriggerOutcomeProblemsFound,
			wantPatched: []string{"50"},
		},
		{
			name:     "pull request: could_not_finish never replaces its own blocking result",
			surface:  newSurface,
			existing: []map[string]any{prRun("completed", "action_required"), cohortRun("completed", "success")},
			outcome:  channelkinds.TriggerOutcomeCouldNotFinish,
			wantKept: true,
		},
		{
			name:        "pull request: the workflow's blocking result does not protect the pull request's passing one",
			surface:     newSurface,
			existing:    []map[string]any{prRun("completed", "success"), cohortRun("completed", "action_required")},
			outcome:     channelkinds.TriggerOutcomeCouldNotFinish,
			wantPatched: []string{"10"},
		},
		{
			name:     "workflow: could_not_finish never replaces its own blocking result",
			surface:  cohortSurface,
			existing: []map[string]any{prRun("completed", "success"), cohortRun("completed", "action_required")},
			outcome:  channelkinds.TriggerOutcomeCouldNotFinish,
			wantKept: true,
		},
		{
			name:        "workflow: the pull request's blocking result does not protect the workflow's passing one",
			surface:     cohortSurface,
			existing:    []map[string]any{prRun("completed", "action_required"), cohortRun("completed", "success")},
			outcome:     channelkinds.TriggerOutcomeCouldNotFinish,
			wantPatched: []string{"50"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.existing = tc.existing
			err := tc.surface(t, g).Conclude(context.Background(), channelkinds.TriggerConclusion{
				Outcome: tc.outcome, Summary: "Synthetic result",
			})
			if tc.wantKept {
				var kept *channelkinds.TriggerAnswerKeptError
				require.ErrorAs(t, err, &kept)
				assert.Equal(t, channelkinds.TriggerOutcomeProblemsFound, kept.Kept)
				assert.Empty(t, g.writes(), "a kept answer writes nothing, to either run")
				return
			}
			require.NoError(t, err)
			assert.Empty(t, created(g), "its own run exists; concluding must not open another")
			assert.Equal(t, tc.wantPatched, patched(g))
		})
	}
}

// The pull-request lookup asks for every run of the name. The API's default
// hands back only the most recent one, which is the workflow's whenever it was
// filed second, and the session would then open a duplicate of its own run.
func TestSharedApp_PullRequestLookupReadsEveryRunOfTheName(t *testing.T) {
	g := newFakeGitHub(t)
	_, err := newSurface(t, g).Claim(context.Background())
	require.NoError(t, err)
	var listed bool
	for _, r := range g.requests {
		if r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/check-runs") {
			listed = true
			assert.Contains(t, r.Query, "filter=all")
			assert.Contains(t, r.Query, "check_name="+fxAppSlug)
		}
	}
	assert.True(t, listed, "the claim must read the commit's check runs")
}
