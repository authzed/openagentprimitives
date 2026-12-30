package slack

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	slackapi "github.com/slack-go/slack"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

const (
	sessionInstructionsActionID = "view_session_instructions"
	sessionDetailsActionID      = "view_session_details"
)

func instructionsButton(sessRef, label string, page int) *slackapi.ButtonBlockElement {
	return slackapi.NewButtonBlockElement(sessionInstructionsActionID,
		encodeApprovalButtonValue(discSessionInstructions, strconv.Itoa(page), "", sessRef),
		slackapi.NewTextBlockObject("plain_text", label, false, false))
}

func detailsButton(sessRef string) *slackapi.ButtonBlockElement {
	return slackapi.NewButtonBlockElement(sessionDetailsActionID,
		encodeApprovalButtonValue(discSessionDetails, "0", "", sessRef),
		slackapi.NewTextBlockObject("plain_text", "Show details", false, false))
}

// openingView is what a summary-mode opening shows: the platform's title, the
// agent's own line under it, and the run's status.
type openingView struct {
	Title string
	Body  string
	Badge v1.OpeningBadge
	Link  string
}

// slackHeaderMax is Slack's limit on a header block's text.
const slackHeaderMax = 150

// openingBlocks renders a summary-mode opening. The title is a header, which is
// plain text, so nothing a goal's author wrote can mention anyone; the body is
// the agent's, written through the same leakage gate as a reply and rendered
// like one. Why the session started is behind Show details, and the exact
// instructions one level further down.
func openingBlocks(o openingView, sessRef string) []slackapi.Block {
	title := []rune(o.Title)
	if len(title) > slackHeaderMax {
		title = append(title[:slackHeaderMax-1], '…')
	}
	blocks := []slackapi.Block{slackapi.NewHeaderBlock(slackapi.NewTextBlockObject("plain_text", string(title), false, false))}
	if o.Body != "" {
		blocks = append(blocks, slackapi.NewSectionBlock(slackapi.NewTextBlockObject("mrkdwn", o.Body, false, false), nil, nil))
	}
	var status []string
	if label := openingBadgeLabel(o.Badge); label != "" {
		status = append(status, label)
	}
	if o.Link != "" {
		status = append(status, "<"+o.Link+"|View report>")
	}
	if len(status) > 0 {
		blocks = append(blocks, slackapi.NewContextBlock("", slackapi.NewTextBlockObject("mrkdwn", strings.Join(status, " · "), false, false)))
	}
	return append(blocks, slackapi.NewActionBlock("", detailsButton(sessRef)))
}

// openingFallbackText is the notification text for a summary-mode opening.
func openingFallbackText(o openingView) string {
	if o.Body == "" {
		return o.Title
	}
	return o.Title + ": " + o.Body
}

// slackModalMaxBlocks is Slack's limit on blocks in a modal view.
const slackModalMaxBlocks = 100

// detailsModal shows the platform's account of why a session started, every
// value escaped so it stays inert, with the exact instructions one click away.
func detailsModal(d *v1.SessionOpeningDetails, sessRef string) slackapi.ModalViewRequest {
	// Room for the references, the instructions button and a truncation note.
	const reserved = 3
	var blocks []slackapi.Block
	truncated := false
sections:
	for _, sec := range d.Sections {
		if len(blocks)+2 > slackModalMaxBlocks-reserved {
			truncated = true
			break
		}
		blocks = append(blocks, slackapi.NewHeaderBlock(slackapi.NewTextBlockObject("plain_text", sec.Heading, false, false)))
		for _, it := range sec.Items {
			if len(blocks)+1 > slackModalMaxBlocks-reserved {
				truncated = true
				break sections
			}
			blocks = append(blocks, slackapi.NewSectionBlock(slackapi.NewTextBlockObject("mrkdwn", detailItemText(it), false, false), nil, nil))
		}
	}
	if truncated {
		blocks = append(blocks, slackapi.NewContextBlock("", slackapi.NewTextBlockObject("plain_text", "Some details were left out; the exact instructions have everything.", false, false)))
	}
	var refs []string
	for _, r := range d.References {
		refs = append(refs, inertProse(r.Label)+": `"+inertSpanValue(r.Text)+"`")
	}
	if len(refs) > 0 {
		blocks = append(blocks, slackapi.NewContextBlock("", slackapi.NewTextBlockObject("mrkdwn", strings.Join(refs, " · "), false, false)))
	}
	blocks = append(blocks, slackapi.NewActionBlock("", instructionsButton(sessRef, "Exact instructions", 0)))
	return slackapi.ModalViewRequest{Type: slackapi.VTModal, Title: slackapi.NewTextBlockObject("plain_text", "Run details", false, false), Close: slackapi.NewTextBlockObject("plain_text", "Close", false, false), Blocks: slackapi.Blocks{BlockSet: blocks}}
}

// slackSectionTextMax is Slack's limit on a section block's text, measured on
// the text as sent: after escaping, so "&" counts as the five of "&amp;".
const slackSectionTextMax = 3000

// detailItemText renders one details item as section mrkdwn: the label in
// bold over the text, both through inertProse so neither can mention anyone
// or auto-link a bare URL. The label carries no backtick at all, so it cannot
// open a fence that the text closes. A text whose swept form would pass Slack's section
// limit is cut BEFORE the sweep, shorter until it fits, so the cut never lands
// inside an entity or between the backticks around a defused link.
func detailItemText(it v1.SessionOpeningDetailItem) string {
	head := ""
	if it.Label != "" {
		// The label's backticks are defanged before the sweep: a fence opened
		// in the label would otherwise pair with one in the text once the two
		// are joined, and leave a URL in the text outside any fence.
		head = "*" + inertProse(neutralizeBackticks(it.Label)) + "*\n"
	}
	raw := []rune(it.Text)
	out := head + inertProse(it.Text)
	for n := len(raw); utf8.RuneCountInString(out) > slackSectionTextMax && n > 0; {
		// Each raw rune sweeps to at most five ("&amp;"), so dropping a fifth
		// of the overflow never cuts more than is needed; repeat until it fits.
		n -= max((utf8.RuneCountInString(out)-slackSectionTextMax+4)/5, 1)
		n = max(n, 0)
		out = head + inertProse(string(raw[:n])+"…")
	}
	return out
}

func unavailableModal(title, message string) slackapi.ModalViewRequest {
	return slackapi.ModalViewRequest{Type: slackapi.VTModal, Title: slackapi.NewTextBlockObject("plain_text", title, false, false), Close: slackapi.NewTextBlockObject("plain_text", "Close", false, false),
		Blocks: slackapi.Blocks{BlockSet: []slackapi.Block{slackapi.NewSectionBlock(slackapi.NewTextBlockObject("plain_text", message, false, false), nil, nil)}}}
}

func (s *slackSender) sendSessionOpening(ctx context.Context, sess channelkinds.SessionInfo, channelID, threadTS string, opening channelevents.SessionOpening) (channelkinds.SubChannelSendResult, error) {
	if opening.Summary == "" || opening.Instructions == "" {
		return channelkinds.SubChannelSendResult{}, fmt.Errorf("session opening requires a summary and exact instructions")
	}
	view := openingView{Title: opening.Summary}
	opts := []slackapi.MsgOption{slackapi.MsgOptionText(openingFallbackText(view), false), slackapi.MsgOptionBlocks(openingBlocks(view, sess.Namespace+"/"+sess.Name)...)}
	if threadTS != "" {
		opts = append(opts, slackapi.MsgOptionTS(threadTS))
	}
	ch, ts, err := s.client.PostMessageContext(ctx, channelID, opts...)
	if err != nil {
		return channelkinds.SubChannelSendResult{}, fmt.Errorf("post session opening: %w", err)
	}
	result := channelkinds.SubChannelSendResult{OpeningMessage: &channelkinds.MessageRef{ChannelID: ch, TS: ts}}
	if threadTS == "" {
		result.External = map[string]string{"channel_id": ch, "thread_ts": ts}
	}
	return result, nil
}

// Each page uses at most 40 plain-text sections below Slack's 3000-character
// limit. Paging exposes every rune without truncating or interpreting markup.
func instructionModal(text, sessRef string, page int) slackapi.ModalViewRequest {
	const chunkSize, chunksPerPage = 2800, 40
	runes := []rune(text)
	pageSize := chunkSize * chunksPerPage
	pages := (len(runes) + pageSize - 1) / pageSize
	if pages == 0 {
		pages = 1
	}
	if page < 0 || page >= pages {
		page = 0
	}
	start, end := page*pageSize, min((page+1)*pageSize, len(runes))
	var blocks []slackapi.Block
	for i := start; i < end; i += chunkSize {
		blocks = append(blocks, slackapi.NewSectionBlock(slackapi.NewTextBlockObject("plain_text", string(runes[i:min(i+chunkSize, end)]), false, false), nil, nil))
	}
	blocks = append(blocks, slackapi.NewContextBlock("", slackapi.NewTextBlockObject("plain_text", fmt.Sprintf("Page %d of %d · %s", page+1, pages, sessRef), false, false)))
	var buttons []slackapi.BlockElement
	if page > 0 {
		button := instructionsButton(sessRef, "Previous page", page-1)
		button.ActionID += "_previous"
		buttons = append(buttons, button)
	}
	if page+1 < pages {
		button := instructionsButton(sessRef, "Next page", page+1)
		button.ActionID += "_next"
		buttons = append(buttons, button)
	}
	if len(buttons) > 0 {
		blocks = append(blocks, slackapi.NewActionBlock("", buttons...))
	}
	return slackapi.ModalViewRequest{Type: slackapi.VTModal, Title: slackapi.NewTextBlockObject("plain_text", "Exact instructions", false, false), Close: slackapi.NewTextBlockObject("plain_text", "Close", false, false), Blocks: slackapi.Blocks{BlockSet: blocks}}
}

type viewUpdater interface {
	UpdateViewContext(context.Context, slackapi.ModalViewRequest, string, string, string) (*slackapi.ViewResponse, error)
}

// inspectableSession returns the session behind a details or instructions
// button, but only to a clicker who may interact with it: both views describe
// a run's terms and instructions, which are the session's, not the channel's.
func (l *slackListener) inspectableSession(ctx context.Context, slackUser, sessRef string) (*v1.AgentSession, error) {
	ns, name, valid := strings.Cut(sessRef, "/")
	if !valid || ns == "" || name == "" || l.deps.K8sClient == nil || l.deps.AuthzReader == nil {
		return nil, fmt.Errorf("session or instruction reader unavailable")
	}
	canonical, err := l.resolveCanonicalForSlackUser(ctx, slackUser)
	if err != nil {
		return nil, err
	}
	if canonical == "" {
		return nil, fmt.Errorf("clicker identity unavailable")
	}
	owner := identity.CanonicalFromTrusted(strings.TrimPrefix(canonical, "user:"), "Slack-signed instruction-view click")
	allowed, err := l.deps.AuthzReader.CheckInteract(ctx, ns, name, owner, true)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, fmt.Errorf("session access denied")
	}
	var sess v1.AgentSession
	if err := l.deps.K8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

// handleSessionInstructionsAction answers the opening's Show details button and
// the Exact instructions pages under it. A session recorded without details (one
// created before they existed) shows its exact instructions instead.
func (l *slackListener) handleSessionInstructionsAction(ctx context.Context, cb slackapi.InteractionCallback) (bool, error) {
	for _, a := range cb.ActionCallback.BlockActions {
		details := a.ActionID == sessionDetailsActionID
		if !details && a.ActionID != sessionInstructionsActionID && a.ActionID != sessionInstructionsActionID+"_previous" && a.ActionID != sessionInstructionsActionID+"_next" {
			continue
		}
		v, ok := decodeApprovalButtonValue(a.Value)
		if !ok || (details && v.V != discSessionDetails) || (!details && v.V != discSessionInstructions) {
			return true, fmt.Errorf("invalid session instructions button")
		}
		page, err := strconv.Atoi(v.R)
		if err != nil {
			return true, fmt.Errorf("invalid instructions page: %w", err)
		}
		sess, err := l.inspectableSession(ctx, cb.User.ID, v.S)
		if err == nil && !details && sess.Spec.Prompt.Inline == "" {
			err = fmt.Errorf("inline instructions unavailable")
		}
		var view slackapi.ModalViewRequest
		switch {
		case err != nil:
			log.FromContext(ctx).Info("session details unavailable", "session", v.S, "clicker", cb.User.ID, "details", details, "err", err)
			if details {
				view = unavailableModal("Run details", "Run details are unavailable.")
			} else {
				view = instructionModal("Exact instructions are unavailable.", v.S, 0)
			}
		case details && sess.Spec.OpeningDetails != nil:
			view = detailsModal(sess.Spec.OpeningDetails, v.S)
		case sess.Spec.Prompt.Inline == "":
			view = unavailableModal("Run details", "Run details are unavailable.")
		default:
			view = instructionModal(sess.Spec.Prompt.Inline, v.S, page)
		}
		if cb.View.ID != "" {
			updater, ok := l.api.(viewUpdater)
			if !ok {
				return true, fmt.Errorf("instruction page updates unavailable")
			}
			_, err = updater.UpdateViewContext(ctx, view, "", cb.View.Hash, cb.View.ID)
		} else {
			_, err = l.api.OpenViewContext(ctx, cb.TriggerID, view)
		}
		if err != nil {
			return true, fmt.Errorf("show session details: %w", err)
		}
		return true, nil
	}
	return false, nil
}
