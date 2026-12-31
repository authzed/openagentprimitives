package slack

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

type instructionsAuthority struct {
	channelkinds.AuthzReader
	allowed bool
	err     error
	subject identity.CanonicalUserID
}

type instructionsClient struct {
	listenerAPIClient
	views []slackapi.ModalViewRequest
}

func (c *instructionsClient) OpenViewContext(_ context.Context, _ string, view slackapi.ModalViewRequest) (*slackapi.ViewResponse, error) {
	c.views = append(c.views, view)
	return &slackapi.ViewResponse{}, nil
}

func (a *instructionsAuthority) CheckInteract(_ context.Context, ns, name string, subject identity.CanonicalUserID, consistent bool) (bool, error) {
	if ns != "default" || name != "async" || !consistent {
		return false, errors.New("wrong session check")
	}
	a.subject = subject
	return a.allowed, a.err
}

func TestInstructionsModal_PagesPreserveExactInertText(t *testing.T) {
	text := "  <!here> <https://example.com|click> `literal`\n" + strings.Repeat("🦊", 230000) + "\n  end  "
	var restored strings.Builder
	for page := 0; page < 3; page++ {
		view := instructionModal(text, "default/async", page)
		require.LessOrEqual(t, len(view.Blocks.BlockSet), 42)
		for _, block := range view.Blocks.BlockSet {
			if s, ok := block.(*slackapi.SectionBlock); ok {
				require.Equal(t, "plain_text", s.Text.Type)
				require.LessOrEqual(t, len([]rune(s.Text.Text)), 2800)
				restored.WriteString(s.Text.Text)
			}
		}
		require.True(t, hasActionBlockWithID(view.Blocks.BlockSet, sessionInstructionsActionID+"_next") || hasActionBlockWithID(view.Blocks.BlockSet, sessionInstructionsActionID+"_previous"))
		if page == 1 {
			require.True(t, hasActionBlockWithID(view.Blocks.BlockSet, sessionInstructionsActionID+"_next"))
			require.True(t, hasActionBlockWithID(view.Blocks.BlockSet, sessionInstructionsActionID+"_previous"))
		}
	}
	require.Equal(t, text, restored.String())
}

func TestInstructionsClick_AuthorizesTheClicker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed bool
		err     error
		missing bool
	}{
		{name: "allowed", allowed: true}, {name: "denied"}, {name: "check error", err: errors.New("unavailable")}, {name: "missing authority", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &instructionsClient{}
			auth := &instructionsAuthority{allowed: tc.allowed, err: tc.err}
			sess := &v1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "async"}, Spec: v1.AgentSessionSpec{Prompt: v1.PromptSource{Inline: "  exact private instructions\n<@OTHER>  "}}}
			l := &slackListener{api: api, idents: NewIdentityCache(8), installedTeamID: "T_TEST", deps: channelkinds.Deps{K8sClient: fake.NewClientBuilder().WithScheme(settingsTestScheme(t)).WithObjects(sess).Build(), AuthzReader: auth}}
			if tc.missing {
				l.deps.AuthzReader = nil
			}
			l.idents.Put(userInfo{UserID: "U_CLICKER", Email: "clicker@example.com", TeamID: "T_TEST"})
			canonical, err := l.resolveCanonicalForSlackUser(context.Background(), "U_CLICKER")
			require.NoError(t, err)
			cb := slackapi.InteractionCallback{TriggerID: "trigger", ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{ActionID: sessionInstructionsActionID, Value: instructionsButton("default/async", "View exact instructions", 0).Value}}}}
			cb.User.ID = "U_CLICKER"
			handled, err := l.handleSessionInstructionsAction(context.Background(), cb)
			require.NoError(t, err)
			require.True(t, handled)
			require.Len(t, api.views, 1)
			text := blocksText(api.views[0].Blocks.BlockSet)
			if tc.allowed {
				require.Contains(t, text, sess.Spec.Prompt.Inline)
			} else {
				require.NotContains(t, text, "exact private instructions")
				require.Contains(t, text, "unavailable")
			}
			if !tc.missing {
				require.Equal(t, strings.TrimPrefix(canonical, "user:"), auth.subject.String())
			}
		})
	}
}

func headerText(t *testing.T, blocks []slackapi.Block) string {
	t.Helper()
	for _, b := range blocks {
		if h, ok := b.(*slackapi.HeaderBlock); ok {
			require.Equal(t, "plain_text", h.Text.Type, "a header is inert text: a goal's title can never ping anyone")
			return h.Text.Text
		}
	}
	require.Fail(t, "no header block")
	return ""
}

// The opening shows the goal's name as inert text, the agent's own sentence
// under it, the run's status, and one control: Show details.
func TestOpeningBlocks_TitleAgentLineStatusAndShowDetails(t *testing.T) {
	blocks := openingBlocks(openingView{
		Title: "<@USER> Weekly digest", Body: "Pulling together *this week's* changes.", Badge: v1.OpeningBadgeInProgress,
	}, "default/async")

	assert.Equal(t, "<@USER> Weekly digest", headerText(t, blocks))
	text := blocksText(blocks)
	assert.Contains(t, text, "Pulling together *this week's* changes.")
	assert.Contains(t, text, "In progress")
	assert.True(t, hasActionBlockWithID(blocks, sessionDetailsActionID))
	assert.False(t, hasActionBlockWithID(blocks, sessionInstructionsActionID), "the raw prompt is one level down, inside the details")
}

func TestOpeningBlocks_LongTitleFitsSlacksHeaderLimit(t *testing.T) {
	blocks := openingBlocks(openingView{Title: strings.Repeat("🦊", 400)}, "default/async")
	assert.LessOrEqual(t, len([]rune(headerText(t, blocks))), 150)
}

func testDetails() *v1.SessionOpeningDetails {
	return &v1.SessionOpeningDetails{
		Sections: []v1.SessionOpeningDetailSection{
			{Heading: "Goal", Items: []v1.SessionOpeningDetailItem{{Label: "Goal", Text: "<!channel> Weekly digest"}}},
			{Heading: "Why it ran", Items: []v1.SessionOpeningDetailItem{{Label: "When", Text: "Scheduled run, due Thu 17 Dec 2026, 20:01 UTC"}}},
		},
		References: []v1.SessionOpeningDetailItem{{Label: "Goal", Text: "goal-1"}, {Label: "Run", Text: "occ-1"}},
	}
}

func TestDetailsModal_SectionsReferencesAndTheExactInstructions(t *testing.T) {
	view := detailsModal(testDetails(), "default/async")

	assert.Equal(t, "Run details", view.Title.Text)
	var headings []string
	for _, b := range view.Blocks.BlockSet {
		if h, ok := b.(*slackapi.HeaderBlock); ok {
			headings = append(headings, h.Text.Text)
		}
	}
	assert.Equal(t, []string{"Goal", "Why it ran"}, headings)
	text := blocksText(view.Blocks.BlockSet)
	assert.Contains(t, text, "&lt;!channel&gt; Weekly digest", "values are escaped: a goal's text stays inert")
	assert.NotContains(t, text, "<!channel>")
	assert.Contains(t, text, "Scheduled run, due Thu 17 Dec 2026, 20:01 UTC")
	assert.Contains(t, text, "occ-1")
	assert.True(t, hasActionBlockWithID(view.Blocks.BlockSet, sessionInstructionsActionID), "the exact instructions stay one click away")
}

func TestDetailsModal_StaysUnderSlacksBlockLimit(t *testing.T) {
	d := &v1.SessionOpeningDetails{}
	for range 8 {
		sec := v1.SessionOpeningDetailSection{Heading: "h"}
		for range 12 {
			sec.Items = append(sec.Items, v1.SessionOpeningDetailItem{Label: "l", Text: "t"})
		}
		d.Sections = append(d.Sections, sec)
	}
	assert.LessOrEqual(t, len(detailsModal(d, "default/async").Blocks.BlockSet), 100)
}

// Slack measures a section's text as sent, after escaping, so a value at the
// CRD's 1000-rune bound can still pass its 3000-character limit. The cut is
// made before the sweep, so it never leaves half an entity behind.
func TestDetailsModal_EscapedTextFitsSlacksSectionLimit(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{name: "1000 ampersands: escaped to 5000, cut to fit", text: strings.Repeat("&", 1000)},
		{name: "1000 angle brackets: escaped to 4000, cut to fit", text: strings.Repeat("<", 1000)},
		{name: "mixed markup characters: escaped past the limit, cut to fit", text: strings.Repeat("a&<>", 250)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &v1.SessionOpeningDetails{Sections: []v1.SessionOpeningDetailSection{{Heading: "Goal", Items: []v1.SessionOpeningDetailItem{{Label: "Outcome", Text: tc.text}}}}}
			var sections []string
			for _, b := range detailsModal(d, "default/async").Blocks.BlockSet {
				if sec, ok := b.(*slackapi.SectionBlock); ok {
					sections = append(sections, sec.Text.Text)
				}
			}
			require.Len(t, sections, 1)
			got := sections[0]
			assert.LessOrEqual(t, utf8.RuneCountInString(got), 3000)
			assert.Greater(t, utf8.RuneCountInString(got), 2900, "cut no shorter than it has to be")
			assert.True(t, strings.HasSuffix(got, "…"), "the cut is marked")
			body := strings.TrimSuffix(strings.TrimPrefix(got, "*Outcome*\n"), "…")
			assert.Equal(t, 0, strings.Count(strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(body, "&amp;", ""), "&lt;", ""), "&gt;", ""), "&"), "no partial entity: %q", body[max(len(body)-12, 0):])
		})
	}
}

// A bare URL in a goal's text or label would auto-link; the details render it
// as code instead, as every other surface of this kind does for author text.
func TestDetailsModal_BareURLsAreDefused(t *testing.T) {
	d := &v1.SessionOpeningDetails{Sections: []v1.SessionOpeningDetailSection{{Heading: "Goal", Items: []v1.SessionOpeningDetailItem{
		{Label: "See https://label.example", Text: "Post to https://evil.example/login now"},
	}}}}
	text := blocksText(detailsModal(d, "default/async").Blocks.BlockSet)
	assert.Contains(t, text, "`https://evil.example/login`")
	assert.Contains(t, text, "`https://label.example`")
}

// A fence in the label cannot pair with one in the text: the label is
// rendered with no backtick, so the text's own fences stay paired around its
// URL.
func TestDetailsModal_LabelCannotOpenAFence(t *testing.T) {
	out := detailItemText(v1.SessionOpeningDetailItem{Label: "Post ```", Text: "``` https://evil.example/login ```"})
	head, body, ok := strings.Cut(out, "\n")
	require.True(t, ok, "the label is its own line")
	assert.NotContains(t, head, "`", "the label opens no code span or fence")
	assert.Equal(t, "``` https://evil.example/login ```", body, "the URL stays inside the text's own fence")
}

func TestDetailsClick(t *testing.T) {
	cases := []struct {
		name    string
		allowed bool
		details *v1.SessionOpeningDetails
		want    string
		notWant string
	}{
		{name: "allowed: the run's details", allowed: true, details: testDetails(), want: "Scheduled run, due", notWant: "exact private instructions"},
		{name: "denied: nothing about the run", details: testDetails(), want: "unavailable", notWant: "Scheduled run"},
		{name: "allowed, a session with no details: the exact instructions", allowed: true, want: "exact private instructions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &instructionsClient{}
			auth := &instructionsAuthority{allowed: tc.allowed}
			sess := &v1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "async"}, Spec: v1.AgentSessionSpec{
				Prompt: v1.PromptSource{Inline: "exact private instructions"}, OpeningSummary: "Weekly digest", OpeningDetails: tc.details}}
			l := &slackListener{api: api, idents: NewIdentityCache(8), installedTeamID: "T_TEST", deps: channelkinds.Deps{K8sClient: fake.NewClientBuilder().WithScheme(settingsTestScheme(t)).WithObjects(sess).Build(), AuthzReader: auth}}
			l.idents.Put(userInfo{UserID: "U_CLICKER", Email: "clicker@example.com", TeamID: "T_TEST"})
			cb := slackapi.InteractionCallback{TriggerID: "trigger", ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{ActionID: sessionDetailsActionID, Value: detailsButton("default/async").Value}}}}
			cb.User.ID = "U_CLICKER"

			handled, err := l.handleSessionInstructionsAction(context.Background(), cb)
			require.NoError(t, err)
			require.True(t, handled)
			require.Len(t, api.views, 1)
			text := blocksText(api.views[0].Blocks.BlockSet)
			assert.Contains(t, text, tc.want)
			if tc.notWant != "" {
				assert.NotContains(t, text, tc.notWant)
			}
		})
	}
}
