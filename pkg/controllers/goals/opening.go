package goals

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/go-logr/logr"

	domain "github.com/authzed/openagentprimitives/pkg/agent/goals"
	"github.com/authzed/openagentprimitives/pkg/agent/sessionschedule"
	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// The CRD's bounds on spec.openingDetails (agentsession_types.go).
const (
	detailMaxItems = 12
	detailMaxLabel = 80
	detailMaxText  = 1000
)

// openingSummary is the run's opening line: the goal's name. Why the run
// started and under what terms is openingDetails', shown behind the opening's
// details control, and the agent writes the human sentence under it.
func openingSummary(g domain.Goal) string {
	return truncate(strings.Join(strings.Fields(g.Title), " "), 2000)
}

// openingInstruction asks the agent for the run opening's human line. The
// opening itself shows only the goal's name; the agent's sentence is what a
// reader actually sees first.
const openingInstruction = " Before anything else, call update_opening_summary with one short, friendly sentence saying what you are doing for this run; it appears under the goal's name at the top of this run, and the platform shows separately why the run started. When you finish, replace it with one short line saying what you delivered."

// openingDetails is the platform's account of this run, recorded on the
// session for a channel to show on request: the goal, why the run started,
// what it may do, its limits, and the identifiers to look it up by. Every
// value is display text; the approved terms themselves stay in the goal store.
// A value that cannot be rendered is left out (or shown in UTC) and logged.
func openingDetails(logger logr.Logger, g domain.Goal, o domain.Occurrence, session string) *v1.SessionOpeningDetails {
	var terms domain.ExecutionTerms
	if g.Execution != nil {
		terms = g.Execution.Terms
	}
	loc := time.UTC
	if terms.Schedule != nil && terms.Schedule.Timezone != "" {
		if l, err := time.LoadLocation(terms.Schedule.Timezone); err == nil {
			loc = l
		} else {
			logger.Info("goal run details: schedule timezone not loadable; showing the due time in UTC", "goal", g.ID, "occurrence", o.ID, "timezone", terms.Schedule.Timezone, "error", err.Error())
		}
	}
	when := o.DueAt.In(loc).Format("Mon 2 Jan 2006, 15:04 MST")

	why := []v1.SessionOpeningDetailItem{}
	if terms.Event != nil {
		why = append(why, item("When", "An event this goal watches for, "+when))
	} else {
		why = append(why, item("When", "Scheduled run, due "+when))
	}
	if terms.Schedule != nil {
		if desc, err := sessionschedule.Describe(*terms.Schedule); err == nil {
			why = append(why, item("Schedule", fmt.Sprintf("%s, up to %d runs", desc, terms.Schedule.MaxRuns)))
		} else {
			logger.Info("goal run details: schedule not describable; leaving out the Schedule line", "goal", g.ID, "occurrence", o.ID, "error", err.Error())
		}
	}
	var approver string
	if g.Execution != nil && g.Execution.Decision != nil && g.Execution.Decision.Approved {
		approver = identity.DecodeForDisplay(g.Execution.Decision.Owner)
	}
	switch {
	case terms.ActionApproval != "standing_plan" && terms.ActionApproval != "standing_private":
		why = append(why, item("Approval", "Each action asks for approval"))
	case approver != "":
		why = append(why, item("Approval", "Approved once by "+approver+" for every run"))
	case terms.ActionApproval == "standing_plan":
		why = append(why, item("Approval", "Approved once by this goal's managers for every run"))
	default:
		why = append(why, item("Approval", "Approved once by you for every run"))
	}

	var may []v1.SessionOpeningDetailItem
	if terms.StandingPlan != nil {
		for _, p := range terms.StandingPlan.Phases {
			handles := make([]string, 0, len(p.Permissions))
			for _, h := range p.Permissions {
				handles = append(handles, h.String())
			}
			text := p.Why
			if len(handles) > 0 {
				text += " (" + strings.Join(handles, ", ") + ")"
			}
			may = append(may, item(p.Label, text))
		}
	}
	if len(terms.AllowedOperations) > 0 {
		// Kept last and kept at all: the allowed operations bound every phase.
		if len(may) >= detailMaxItems {
			may = may[:detailMaxItems-1]
		}
		may = append(may, item("Allowed operations", strings.Join(terms.AllowedOperations, ", ")))
	}

	sections := []v1.SessionOpeningDetailSection{
		{Heading: "Goal", Items: []v1.SessionOpeningDetailItem{item("Name", g.Title), item("Outcome", g.Outcome)}},
		{Heading: "Why it ran", Items: why},
	}
	if len(may) > 0 {
		sections = append(sections, v1.SessionOpeningDetailSection{Heading: "What it may do", Items: capItems(may)})
	}
	sections = append(sections, v1.SessionOpeningDetailSection{Heading: "Limits", Items: []v1.SessionOpeningDetailItem{
		item("Time", (time.Duration(terms.Bounds.DurationSeconds) * time.Second).String()),
		item("Turns", strconv.FormatInt(terms.Bounds.Turns, 10)),
		item("Tokens", humanize.Comma(terms.Bounds.Tokens)),
	}})

	return &v1.SessionOpeningDetails{
		Purpose:    truncate(strings.Join(strings.Fields(g.Outcome), " "), detailMaxText),
		Sections:   sections,
		References: []v1.SessionOpeningDetailItem{item("Goal", g.ID), item("Run", o.ID), item("Session", session)},
	}
}

func item(label, text string) v1.SessionOpeningDetailItem {
	return v1.SessionOpeningDetailItem{
		Label: truncate(strings.Join(strings.Fields(label), " "), detailMaxLabel),
		Text:  truncate(strings.TrimSpace(text), detailMaxText),
	}
}

func capItems(items []v1.SessionOpeningDetailItem) []v1.SessionOpeningDetailItem {
	if len(items) > detailMaxItems {
		return items[:detailMaxItems]
	}
	return items
}

// truncate cuts s to at most n runes, marking a cut with an ellipsis.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
