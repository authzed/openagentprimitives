package goals

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	domain "github.com/authzed/openagentprimitives/pkg/agent/goals"
	"github.com/authzed/openagentprimitives/pkg/agent/sessionschedule"
	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
)

// The opening is the goal's name and nothing else: why the run started and
// under what terms is in the details, and the agent writes the human line.
func TestOpeningSummary_IsTheGoalTitle(t *testing.T) {
	assert.Equal(t, "Weekly digest", openingSummary(domain.Goal{Title: "Weekly\n  digest", Outcome: "Post a digest."}))
	long := openingSummary(domain.Goal{Title: strings.Repeat("🦊", 3000)})
	assert.Len(t, []rune(long), 2000)
	assert.True(t, strings.HasSuffix(long, "…"))
}

func mustHandle(s string) permsurface.Handle {
	h, err := permsurface.ParseHandle(s)
	if err != nil {
		panic(err)
	}
	return h
}

func groupGoalForDetails() (domain.Goal, domain.Occurrence) {
	due := time.Date(2026, 12, 17, 20, 1, 0, 0, time.UTC)
	g := domain.Goal{
		ID: "goal-1", Title: "Weekly digest", Outcome: "Post a digest of last week's changes.",
		Execution: &domain.ExecutionConsent{Decision: &domain.ExecutionDecision{Approved: true, Owner: "user:" + base64.RawURLEncoding.EncodeToString([]byte("alice@example.com"))}, Terms: domain.ExecutionTerms{
			ActionApproval:    "standing_plan",
			Schedule:          &sessionschedule.Spec{Kind: "weekly", Timezone: "UTC", Weekdays: []int{4}, MaxRuns: 12, RunWindowSeconds: 3600},
			Bounds:            domain.ExecutionBounds{DurationSeconds: 900, Turns: 40, Tokens: 400000},
			AllowedOperations: []string{"respond_to_user"},
			StandingPlan: &plangate.Plan{Phases: []plangate.Phase{
				{Label: "Research", Why: "Hand the reading to the researcher", Permissions: []permsurface.Handle{mustHandle("tool:delegate")}},
				{Label: "Post", Why: "Post the digest here", Permissions: []permsurface.Handle{mustHandle("perm:execute:agent_goal_execution")}},
			}},
		}},
	}
	return g, domain.Occurrence{ID: "occ-1", DueAt: due}
}

func section(t *testing.T, d *v1.SessionOpeningDetails, heading string) map[string]string {
	t.Helper()
	for _, s := range d.Sections {
		if s.Heading == heading {
			out := map[string]string{}
			for _, it := range s.Items {
				out[it.Label] = it.Text
			}
			return out
		}
	}
	require.Failf(t, "missing section", "no %q section in %+v", heading, d.Sections)
	return nil
}

func TestOpeningDetails_DescribeWhyAndUnderWhatTermsARunStarted(t *testing.T) {
	g, o := groupGoalForDetails()
	d := openingDetails(logr.Discard(), g, o, "team/goal-abc")
	require.NotNil(t, d)
	assert.Equal(t, "Post a digest of last week's changes.", d.Purpose, "the one line an alert shows")

	assert.Equal(t, map[string]string{"Name": "Weekly digest", "Outcome": "Post a digest of last week's changes."}, section(t, d, "Goal"))

	why := section(t, d, "Why it ran")
	assert.Equal(t, "Scheduled run, due Thu 17 Dec 2026, 20:01 UTC", why["When"])
	assert.Contains(t, why["Schedule"], "up to 12 runs")
	assert.Equal(t, "Approved once by alice@example.com for every run", why["Approval"], "the person who approved is named")

	may := section(t, d, "What it may do")
	assert.Equal(t, "Hand the reading to the researcher (tool:delegate)", may["Research"])
	assert.Equal(t, "Post the digest here (perm:execute:agent_goal_execution)", may["Post"])
	assert.Equal(t, "respond_to_user", may["Allowed operations"])

	assert.Equal(t, map[string]string{"Time": "15m0s", "Turns": "40", "Tokens": "400,000"}, section(t, d, "Limits"))

	assert.Equal(t, []v1.SessionOpeningDetailItem{
		{Label: "Goal", Text: "goal-1"}, {Label: "Run", Text: "occ-1"}, {Label: "Session", Text: "team/goal-abc"},
	}, d.References)
}

func TestOpeningDetails_ApprovalWording(t *testing.T) {
	cases := []struct {
		name, approval string
		event          bool
		wantWhen       string
		wantApproval   string
	}{
		{name: "private schedule: the approver is named", approval: "standing_private",
			wantWhen: "Scheduled run, due Thu 17 Dec 2026, 20:01 UTC", wantApproval: "Approved once by alice@example.com for every run"},
		{name: "private watch: started by the watched event", approval: "standing_private", event: true,
			wantWhen: "An event this goal watches for, Thu 17 Dec 2026, 20:01 UTC", wantApproval: "Approved once by alice@example.com for every run"},
		{name: "no standing approval: each action asks", approval: "",
			wantWhen: "Scheduled run, due Thu 17 Dec 2026, 20:01 UTC", wantApproval: "Each action asks for approval"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, o := groupGoalForDetails()
			g.Execution.Terms.ActionApproval = tc.approval
			if tc.event {
				g.Execution.Terms.Event = &domain.EventWatch{}
			}
			why := section(t, openingDetails(logr.Discard(), g, o, "team/goal-abc"), "Why it ran")
			assert.Equal(t, tc.wantWhen, why["When"])
			assert.Equal(t, tc.wantApproval, why["Approval"])
		})
	}
}

// Every value fits the CRD's bounds, so a long goal cannot make the session
// unwritable.
func TestOpeningDetails_StayWithinTheCRDBounds(t *testing.T) {
	g, o := groupGoalForDetails()
	g.Outcome = strings.Repeat("x", 5000)
	for range 20 {
		g.Execution.Terms.StandingPlan.Phases = append(g.Execution.Terms.StandingPlan.Phases,
			plangate.Phase{Label: strings.Repeat("L", 200), Why: "w"})
	}
	d := openingDetails(logr.Discard(), g, o, "team/goal-abc")
	assert.LessOrEqual(t, len(d.Sections), 8)
	for _, s := range d.Sections {
		assert.LessOrEqual(t, len(s.Items), 12, s.Heading)
		for _, it := range s.Items {
			assert.LessOrEqual(t, len([]rune(it.Label)), 80)
			assert.LessOrEqual(t, len([]rune(it.Text)), 1000)
		}
	}
}

// Without a recorded decision there is nobody to name; the line says who the
// approval belongs to instead of claiming someone approved.
func TestOpeningDetails_StandingApprovalWithoutADecisionNamesNoOne(t *testing.T) {
	g, o := groupGoalForDetails()
	g.Execution.Decision = nil
	why := section(t, openingDetails(logr.Discard(), g, o, "team/goal-abc"), "Why it ran")
	assert.Equal(t, "Approved once by this goal's managers for every run", why["Approval"])
}

// A schedule the details cannot describe leaves its line out, and says so in
// the log rather than dropping the error.
func TestOpeningDetails_UndescribableScheduleIsLoggedAndLeftOut(t *testing.T) {
	g, o := groupGoalForDetails()
	g.Execution.Terms.Schedule.Kind = "no-such-kind"
	g.Execution.Terms.Schedule.Timezone = "Not/AZone"
	var lines []string
	logger := funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{})

	why := section(t, openingDetails(logger, g, o, "team/goal-abc"), "Why it ran")

	assert.NotContains(t, why, "Schedule", "the line is left out")
	assert.Equal(t, "Scheduled run, due Thu 17 Dec 2026, 20:01 UTC", why["When"], "an unknown zone falls back to UTC")
	joined := strings.Join(lines, "\n")
	assert.Contains(t, joined, "schedule not describable")
	assert.Contains(t, joined, "no-such-kind")
	assert.Contains(t, joined, "timezone not loadable")
	assert.Contains(t, joined, `"goal"="goal-1"`)
}
