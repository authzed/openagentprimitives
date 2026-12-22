package actionreview_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/actionreview"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/judge"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

type fakeTool struct {
	facts    browser.ActionFacts
	acting   bool
	err      error
	expected map[string]browser.ActionFacts
}

func (f *fakeTool) ReviewFacts(context.Context, json.RawMessage) (browser.ActionFacts, bool, error) {
	return f.facts, f.acting, f.err
}
func (f *fakeTool) ExpectReviewed(id string, facts browser.ActionFacts) {
	if f.expected == nil {
		f.expected = map[string]browser.ActionFacts{}
	}
	f.expected[id] = facts
}
func (f *fakeTool) RequireReview() {}

type fakeJudge struct {
	d      judge.Decision
	reason string
	err    error
	calls  int
}

func (j *fakeJudge) Judge(context.Context, judge.Action, judge.PageContext) (judge.Decision, string, error) {
	j.calls++
	return j.d, j.reason, j.err
}

var (
	placeOrder = browser.ActionFacts{Op: "click", Role: "button", Text: "place order", FormAction: "/orders",
		Host: "shop.example", PageURL: "https://shop.example/cart", Submits: true, FormHasSubmit: true}
	pricingLink = browser.ActionFacts{Op: "click", Role: "link", Text: "pricing", FormAction: "/pricing", PlainLink: true,
		Host: "shop.example", PageURL: "https://shop.example/"}
)

// askTimeout is the approval wait the hook is configured with; every ask
// must carry it so the call stops waiting when the card expires.
const askTimeout = 3 * time.Minute

func eval(t *testing.T, tool *fakeTool, j actionreview.Judge, name, useID string) pipeline.Decision {
	t.Helper()
	h := &actionreview.Hook{
		Timeout: askTimeout,
		Lookup: func(n string) (actionreview.Target, bool) {
			if n == "web_click" {
				return actionreview.Target{Tool: tool, Judge: j}, true
			}
			return actionreview.Target{}, false
		},
	}
	return h.Eval(context.Background(), pipeline.Input{Point: pipeline.PreToolCall,
		Tool: &pipeline.ToolCallInfo{Name: name, Args: json.RawMessage(`{"ref":"e1"}`), UseID: useID}})
}

func TestHook(t *testing.T) {
	cases := []struct {
		name      string
		tool      *fakeTool
		judge     *fakeJudge
		nilJudge  bool
		toolName  string
		useID     string
		wantAsk   bool
		wantDeny  bool
		wantBy    string
		wantJudge int
	}{
		{name: "another tool: not reviewed", tool: &fakeTool{acting: true, facts: placeOrder}, judge: &fakeJudge{}, toolName: "web_fetch"},
		{name: "a browser call that does not act: not reviewed", tool: &fakeTool{acting: false}, judge: &fakeJudge{}},
		{name: "plainly changes nothing: cleared without the model", tool: &fakeTool{acting: true, facts: pricingLink}, judge: &fakeJudge{}},
		{name: "model says proceed: runs, no ask", tool: &fakeTool{acting: true, facts: placeOrder},
			judge: &fakeJudge{d: judge.DecisionProceed, reason: "fine"}, wantJudge: 1},
		{name: "model says ask: a person is asked", tool: &fakeTool{acting: true, facts: placeOrder},
			judge: &fakeJudge{d: judge.DecisionAsk, reason: "places an order"}, wantAsk: true, wantBy: "model", wantJudge: 1},
		{name: "model unreachable: a person is asked", tool: &fakeTool{acting: true, facts: placeOrder},
			judge: &fakeJudge{err: errors.New("503")}, wantAsk: true, wantBy: "unavailable", wantJudge: 1},
		{name: "answer out of form: a person is asked", tool: &fakeTool{acting: true, facts: placeOrder},
			judge: &fakeJudge{err: fmt.Errorf("%w: prose", judge.ErrUnparseable)}, wantAsk: true, wantBy: "unparseable", wantJudge: 1},
		{name: "no model configured: a person is asked", tool: &fakeTool{acting: true, facts: placeOrder},
			nilJudge: true, wantAsk: true, wantBy: "unavailable"},
		{name: "the target cannot be read: refused", tool: &fakeTool{acting: true, err: errors.New("stale ref")},
			judge: &fakeJudge{}, wantDeny: true},
		{name: "no call id to bind the review to: refused", tool: &fakeTool{acting: true, facts: placeOrder},
			judge: &fakeJudge{d: judge.DecisionProceed}, useID: "-", wantDeny: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, useID := tc.toolName, tc.useID
			if name == "" {
				name = "web_click"
			}
			switch useID {
			case "":
				useID = "toolu_1"
			case "-":
				useID = ""
			}
			var j actionreview.Judge = tc.judge
			if tc.nilJudge {
				j = nil
			}
			d := eval(t, tc.tool, j, name, useID)
			if tc.wantDeny {
				assert.Equal(t, pipeline.Deny, d.Verdict)
				assert.Nil(t, d.Approval)
				return
			}
			assert.Equal(t, pipeline.Allow, d.Verdict)
			if tc.wantAsk {
				require.NotNil(t, d.Approval)
				assert.Equal(t, actionreview.AskKind, d.Approval.Kind)
				assert.Empty(t, d.Approval.CoalesceKey, "one ask per call, never merged with another")
				assert.Equal(t, tc.wantBy, d.Approval.Payload["by"])
				assert.Equal(t, placeOrder, d.Approval.Payload["facts"])
				assert.Equal(t, askTimeout, d.Approval.Timeout, "the ask waits as long as the card stays live")
			} else {
				assert.Nil(t, d.Approval)
			}
			if tc.judge != nil {
				assert.Equal(t, tc.wantJudge, tc.judge.calls)
			}
			if name == "web_click" && tc.tool.acting && tc.tool.err == nil {
				assert.Equal(t, tc.tool.facts, tc.tool.expected[useID], "what was reviewed is recorded against the call")
			}
		})
	}
}
