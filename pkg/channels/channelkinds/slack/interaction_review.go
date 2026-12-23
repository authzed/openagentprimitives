// pkg/channels/channelkinds/slack/interaction_review.go
//
// The review step of an approval whose card is private.
//
// A public approval note shows the conversation nothing but the publisher's
// one-line note. When the category's card may hold something private
// (channelinteractions.Category.CardIsPublic is false) the note carries a
// single Review button instead of the decision, and this file is what that
// button does:
//
//  1. Ask the decision pipe whether the clicker could decide this request
//     (channelkinds.InteractionReviewer) — the same checks a decision click
//     meets, so the people who may read the card are exactly the people who
//     may answer it.
//  2. If they could, open a MODAL holding the full card, its details, and the
//     Approve/Deny buttons. If they could not, tell them so privately and
//     open nothing.
//
// Nothing private is ever posted into the conversation: the card exists only
// inside the modal, for the one person who opened it, and when the request is
// resolved the note is edited to the verdict and the publisher's note text
// alone (buildInteractionAppliedPublicBlocks). So there is no private message
// to settle afterwards, and nothing is lost on a reload — Review can simply
// be clicked again.
//
// A decision made in the modal goes down the ordinary decision path
// (handleInteractionDecisionClick), which re-checks standing. The review
// check is what guards the READ; it is never what authorizes the decision.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	slackapi "github.com/slack-go/slack"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// interactionReviewModalCallbackID identifies the review modal, so a decision
// click arriving from inside it can be told from any other view.
const interactionReviewModalCallbackID = "ap_interaction_review"

// interactionReviewCheckTimeout bounds the eligibility check.
//
// Slack accepts a views.open only within about three seconds of the click
// that produced its trigger_id. The check is one standing lookup and one
// record read, ordinarily tens of milliseconds, so it runs BEFORE the modal
// opens rather than behind a loading view: nobody is ever shown a modal for a
// request they turn out not to be allowed to read. If the check has not
// answered in this long the modal could no longer open anyway, and the
// clicker is told to try again instead.
const interactionReviewCheckTimeout = 2 * time.Second

// interactionReviewMetadata rides in the review modal's private_metadata.
type interactionReviewMetadata struct {
	// ResponseURL is the response_url of the Review click, which addresses the
	// public note. A button inside a modal has no response_url of its own, so
	// a decision made there borrows this one: it is how the outcome reaches
	// the note even when this process has forgotten where the note is, and
	// the fallback for a private reply.
	ResponseURL string `json:"u,omitempty"`
	// Note is where the Review click was made — the note's conversation and
	// thread — so a private reply to a decision made in the modal is posted
	// in that thread, where the person is looking.
	Note clickTarget `json:"n,omitempty"`
}

// clickReplyTarget is where a private reply to cb belongs: where it was made,
// or, for a click inside the review modal, where the note that opened it is.
func clickReplyTarget(ctx context.Context, cb slackapi.InteractionCallback) clickTarget {
	if t := clickTargetOf(cb); t.ChannelID != "" {
		return t
	}
	if cb.View.CallbackID != interactionReviewModalCallbackID || cb.View.PrivateMetadata == "" {
		return clickTarget{}
	}
	var md interactionReviewMetadata
	if err := json.Unmarshal([]byte(cb.View.PrivateMetadata), &md); err != nil {
		log.FromContext(ctx).Info("interaction review: modal metadata is unreadable; replying without its conversation",
			"callbackID", cb.View.CallbackID, "viewID", cb.View.ID, "clicker", cb.User.ID, "err", err.Error())
		return clickTarget{}
	}
	return md.Note
}

// decisionResponseRef returns the response_url a decision click should carry:
// the click's own, or — for a click inside the review modal, which has none —
// the one the modal was opened with.
//
// Unreadable metadata is logged, not swallowed: without the response_url a
// refused decision cannot be answered privately and the note cannot be
// reached through the click, and nothing else would say why.
func decisionResponseRef(ctx context.Context, cb slackapi.InteractionCallback) string {
	if cb.ResponseURL != "" {
		return cb.ResponseURL
	}
	if cb.View.CallbackID != interactionReviewModalCallbackID || cb.View.PrivateMetadata == "" {
		return ""
	}
	var md interactionReviewMetadata
	if err := json.Unmarshal([]byte(cb.View.PrivateMetadata), &md); err != nil {
		log.FromContext(ctx).Info("interaction review: modal metadata is unreadable; the decision carries no response_url",
			"callbackID", cb.View.CallbackID, "viewID", cb.View.ID, "clicker", cb.User.ID, "err", err.Error())
		return ""
	}
	return md.ResponseURL
}

// handleInteractionReviewClick recognizes a public note's Review button
// (action_id noteReviewActionID, value v:"interaction_review") and opens the
// request's card in a modal for a clicker who may decide it.
//
// Returns (true, nil) for a recognized click that was answered — with the
// modal or with a private refusal — and (true, err) when it could not be
// answered at all; (false, nil) falls through to the next handler.
//
// Fail closed throughout: with no reviewer wired, on a check error, on a
// check that does not answer in time, or when the request itself cannot be
// found, the clicker gets a private message and NO part of the card.
func (l *slackListener) handleInteractionReviewClick(ctx context.Context, cb slackapi.InteractionCallback) (bool, error) {
	for _, a := range cb.ActionCallback.BlockActions {
		if a.ActionID != noteReviewActionID {
			continue
		}
		v, ok := decodeApprovalButtonValue(a.Value)
		if !ok || v.V != discInteractionReview {
			continue
		}
		ns, name, ok := strings.Cut(v.S, "/")
		if !ok || ns == "" || name == "" {
			return true, fmt.Errorf("interaction review: malformed session ref %q", v.S)
		}
		if v.R == "" || v.C == "" {
			return true, fmt.Errorf("interaction review: button value missing request or category (session=%s)", v.S)
		}
		logger := log.FromContext(ctx).WithValues(
			"session", v.S, "category", v.C, "requestRef", v.R, "clicker", cb.User.ID)
		tell := func(reply clickReply) { l.replyToClick(ctx, cb, reply, v.R) }

		if l.deps.InteractionReviewer == nil {
			logger.Info("interaction review: no reviewer wired; refusing to show the request")
			tell(replyReviewUnavailable)
			return true, nil
		}

		clicker := l.resolveIdentity(ctx, cb.User.ID)
		checkCtx, cancel := context.WithTimeout(ctx, interactionReviewCheckTimeout)
		answer, err := l.deps.InteractionReviewer.ReviewInteraction(checkCtx, channelkinds.InteractionReviewQuery{
			Session:    channelevents.SessionRef{Namespace: ns, Name: name},
			Category:   v.C,
			RequestRef: v.R,
			Clicker: channelevents.ExternalIdentity{
				Kind:       identity.KindSlack,
				ExternalID: identity.RawExternalID(cb.User.ID),
				Email:      clicker.Email,
				TeamScope:  clicker.TeamScope,
			},
		})
		cancel()
		if err != nil {
			tell(replyReviewCheckFailed)
			return true, fmt.Errorf("interaction review: eligibility check (requestRef=%s, clicker=%s): %w", v.R, cb.User.ID, err)
		}
		if !answer.Allowed {
			logger.Info("interaction review: clicker may not review this request; refused",
				"class", answer.Class, "reason", answer.Reason)
			tell(rejectionReply(answer.Class, answer.Reason, answer.OriginalDecider, answer.OriginalOutcome, true))
			return true, nil
		}

		// The card to show: this process's own record of the request when it
		// still has one, else the durable record the reviewer read. A category
		// that stores no request leaves nothing to show after a restart, and
		// the clicker is told that plainly rather than shown an empty modal.
		var req *channelevents.InteractionRequestPayload
		if l.interactionDelivery != nil {
			if cached, ok := l.interactionDelivery.getRequest(v.R); ok {
				req = &cached
			}
		}
		if req == nil && answer.Request != nil {
			// The durable copy is the payload as published: its mentions were
			// never resolved, which only the delivery path does. Resolve them
			// here, or the requester shows as a bare email or ID. The cached
			// copy above is already resolved; resolving it again would escape
			// its mentions.
			resolved := l.resolveReviewMentions(ctx, *answer.Request, logger)
			req = &resolved
		}
		if req == nil {
			logger.Info("interaction review: request is no longer available to show (no cached or durable copy)")
			tell(replyNoLongerAvailable)
			return true, nil
		}
		if req.Category != v.C || req.RequestRef != v.R {
			logger.Info("interaction review: recorded request does not match the button; refusing",
				"recordedCategory", req.Category, "recordedRequestRef", req.RequestRef)
			tell(replyNoLongerAvailable)
			return true, nil
		}

		view, err := buildInteractionReviewModal(*req, v.S, cb.ResponseURL, clickTargetOf(cb))
		if err != nil {
			tell(replyOpenFailed)
			return true, fmt.Errorf("interaction review: build modal (requestRef=%s, clicker=%s): %w", v.R, cb.User.ID, err)
		}
		if _, err := l.api.OpenViewContext(ctx, cb.TriggerID, view); err != nil {
			tell(replyOpenFailed)
			return true, fmt.Errorf("interaction review: views.open (requestRef=%s, clicker=%s): %w", v.R, cb.User.ID, err)
		}
		logger.Info("interaction review: modal opened")
		return true, nil
	}
	return false, nil
}

// interactionReviewMentionTimeout bounds the mention lookups for a request
// read from its durable record. The eligibility check may already have spent
// most of the trigger_id's three seconds; a lookup that misses falls back to
// the inert display text.
const interactionReviewMentionTimeout = 500 * time.Millisecond

// resolveReviewMentions resolves a durable request's field mentions and
// excerpt the way sendRequest does at delivery. With no Slack client it drops
// the fields' Mentions instead, so their Values are escaped as plain text
// rather than passed through as if already resolved.
func (l *slackListener) resolveReviewMentions(ctx context.Context, req channelevents.InteractionRequestPayload, logger logr.Logger) channelevents.InteractionRequestPayload {
	cli := l.ephemeralSurface()
	if cli == nil {
		logger.Info("interaction review: no Slack client to resolve the request's mentions; showing their display text")
		fields := make([]channelevents.InteractionField, len(req.Fields))
		for i, f := range req.Fields {
			f.Mentions = nil
			fields[i] = f
		}
		req.Fields = fields
		return req
	}
	ctx, cancel := context.WithTimeout(ctx, interactionReviewMentionTimeout)
	defer cancel()
	req.Fields = resolveFieldMentions(ctx, cli, req.Fields, logger, req.RequestRef)
	req.Excerpt = resolveExcerptMentions(ctx, cli, req.Excerpt, logger, req.RequestRef)
	return req
}

// buildInteractionReviewModal renders a request's full card as a modal: the
// card itself, its Details when it carries any, and its action buttons.
//
// It is a WIRE BOUNDARY like buildInteractionRequestBlocks — req is the
// publisher's payload verbatim — so it is made inert first
// (escapePublisherPayload). The card is drawn with the section-and-context
// rendering (buildNoticeFallbackBlocks) rather than the container block the
// in-thread card uses, because a modal accepts only the long-established
// block types; and each section is split to Slack's per-section limit, since
// one oversized section fails the whole views.open and an approver who cannot
// open the card cannot decide at all.
//
// Details are inlined rather than left behind a Show-Details button: this
// modal IS the private view, and it has already established that its reader
// may decide the request.
func buildInteractionReviewModal(req channelevents.InteractionRequestPayload, sessRef, responseURL string, note clickTarget) (slackapi.ModalViewRequest, error) {
	cat, ok := channelinteractions.Get(req.Category)
	if !ok {
		cat = channelinteractions.Category{Tone: channelinteractions.ToneRoutine}
	}

	// Each fact is stated once. The card above owns what an approver decides
	// on — what is asked, why, what it touches — and the details below own the
	// arguments and the technical material. Where a tool approval's details
	// repeat a card row, the copy that belongs to the other half is dropped:
	// the tool's description (often written for machines, such as a
	// toolspec's argv rules) moves down into the technical details, and the
	// justification already on the card is not repeated below. The session
	// moves down too, into the technical footer. Matching is on the values
	// themselves, so a card whose rows say something else keeps them.
	shownReq := req
	var toolDetails *channelevents.ToolApprovalDetails
	if trimmed := bytes.TrimSpace(req.Details); len(trimmed) > 0 && trimmed[0] == '{' {
		var d channelevents.ToolApprovalDetails
		if err := json.Unmarshal(trimmed, &d); err != nil {
			return slackapi.ModalViewRequest{}, fmt.Errorf("decode details: %w", err)
		}
		toolDetails = &d
	}
	var shown detailsAlreadyShown
	if toolDetails != nil {
		toolText := strings.TrimSpace(toolDetails.ToolDescription)
		reason := strings.TrimSpace(toolDetails.Justification)
		shownReq.Fields = nil
		for _, f := range req.Fields {
			value := strings.TrimSpace(f.Value)
			if toolText != "" && value == toolText {
				continue // stated under Technical details instead
			}
			if reason != "" && value == reason {
				shown.justification = true
			}
			shownReq.Fields = append(shownReq.Fields, f)
		}
		// The technical footer names the session; the card need not.
		shownReq.AgentSessionRef = channelevents.SessionRef{}
	}

	card := escapePublisherPayload(shownReq)
	card.Details = nil // shown below, not offered as a button
	actions := card.Actions
	card.Actions = nil

	var cardBlocks []slackapi.Block
	for _, b := range buildNoticeFallbackBlocks(card, cat.Tone, cat.Terminal, sessRef) {
		cardBlocks = append(cardBlocks, splitOversizeSection(b)...)
	}
	var detailBlocks []slackapi.Block
	switch {
	case toolDetails != nil:
		detailBlocks = append([]slackapi.Block{slackapi.NewDividerBlock()},
			renderToolApprovalDetails(*toolDetails, req.RequestRef, sessRef, shown)...)
	case len(req.Details) > 0:
		rendered, err := renderRawInteractionDetailsModal(req.Details, req.RequestRef, sessRef)
		if err != nil {
			return slackapi.ModalViewRequest{}, fmt.Errorf("render details: %w", err)
		}
		detailBlocks = append([]slackapi.Block{slackapi.NewDividerBlock()}, rendered...)
	}
	var actionBlocks []slackapi.Block
	if elements := interactionActionElements(channelevents.InteractionRequestPayload{
		RequestRef: req.RequestRef, Category: req.Category, Actions: actions,
	}, sessRef); len(elements) > 0 {
		actionBlocks = []slackapi.Block{slackapi.NewActionBlock("interaction_actions", elements...)}
	}
	blocks := fitReviewModalBlocks(cardBlocks, detailBlocks, actionBlocks)

	md, err := json.Marshal(interactionReviewMetadata{ResponseURL: responseURL, Note: note})
	if err != nil {
		return slackapi.ModalViewRequest{}, fmt.Errorf("encode metadata: %w", err)
	}
	return slackapi.ModalViewRequest{
		Type:            slackapi.VTModal,
		CallbackID:      interactionReviewModalCallbackID,
		PrivateMetadata: string(md),
		Title:           slackapi.NewTextBlockObject(slackapi.PlainTextType, "Review request", true, false),
		Close:           slackapi.NewTextBlockObject(slackapi.PlainTextType, "Close", true, false),
		Blocks:          slackapi.Blocks{BlockSet: blocks},
	}, nil
}

// slackModalMaxBlocks is the most blocks Slack accepts in one modal view. A
// view over it is refused whole.
const slackModalMaxBlocks = 100

// reviewModalShortenedNotice is shown in place of whatever was cut from a
// request too long for one modal.
const reviewModalShortenedNotice = "_This request is too long to show in full here, so part of it has been left out. " +
	"Ask the requester for the rest before you decide._"

// fitReviewModalBlocks assembles the review modal's body — card, then
// details, then the action buttons — within Slack's block limit.
//
// Over the limit, Slack refuses the whole view, and an approver who cannot
// open the card cannot decide at all. So an over-long request is shortened
// rather than failed: the card's sections are cut from the end first, since
// they are what grows without bound, then the details if the card alone was
// not enough — but never the card's first block; a notice says so where the
// cut was made. The action buttons are
// never cut and always come last, because a modal that shows the request but
// offers no way to answer it is the same dead end.
func fitReviewModalBlocks(card, details, actions []slackapi.Block) []slackapi.Block {
	if len(card)+len(details)+len(actions) <= slackModalMaxBlocks {
		return slices.Concat(card, details, actions)
	}
	notice := slackapi.NewContextBlock("",
		slackapi.NewTextBlockObject(slackapi.MarkdownType, reviewModalShortenedNotice, false, false))
	// Room for everything except the buttons and the notice itself.
	room := max(slackModalMaxBlocks-len(actions)-1, 0)
	// The card's first block is reserved before the details are sized: it
	// holds the lead and the start of the body, and a modal showing details
	// and buttons with none of what is being decided is not a card at all.
	keepDetails := min(len(details), max(room-min(len(card), 1), 0))
	keepCard := min(len(card), room-keepDetails)
	return slices.Concat(card[:keepCard], []slackapi.Block{notice}, details[:keepDetails], actions)
}

// splitOversizeSection returns b unchanged unless it is a text section longer
// than Slack allows, in which case it is split into consecutive sections that
// together carry all of its text.
func splitOversizeSection(b slackapi.Block) []slackapi.Block {
	sec, ok := b.(*slackapi.SectionBlock)
	if !ok || sec.Text == nil || len([]rune(sec.Text.Text)) <= slackSectionMaxRunes {
		return []slackapi.Block{b}
	}
	var out []slackapi.Block
	for _, chunk := range chunkForSlackSection(sec.Text.Text, slackSectionMaxRunes) {
		out = append(out, slackapi.NewSectionBlock(
			slackapi.NewTextBlockObject(sec.Text.Type, chunk, false, false), nil, nil))
	}
	return out
}

// interactionReviewSentView is what the review modal becomes once a decision
// made in it has been handed to the decision pipe. It says "sent", not
// "applied": the pipe re-checks standing and state, and its answer shows up
// on the request's message in the conversation — or, if the decision was
// refused, as a private reply there.
func interactionReviewSentView() slackapi.ModalViewRequest {
	return slackapi.ModalViewRequest{
		Type:       slackapi.VTModal,
		CallbackID: interactionReviewModalCallbackID,
		Title:      slackapi.NewTextBlockObject(slackapi.PlainTextType, "Review request", true, false),
		Close:      slackapi.NewTextBlockObject(slackapi.PlainTextType, "Close", true, false),
		Blocks: slackapi.Blocks{BlockSet: []slackapi.Block{slackapi.NewSectionBlock(
			slackapi.NewTextBlockObject(slackapi.MarkdownType,
				"Your decision was sent. The request's message in the conversation shows the outcome; "+
					"if your decision could not be applied you will get a private reply there.",
				false, false), nil, nil)}},
	}
}

// settleReviewModal replaces the review modal's card with a short
// confirmation once a decision made in it has been published, so its buttons
// cannot be pressed a second time. Best-effort: the decision is already on
// its way, so a failure to update the view is logged and nothing more.
func (l *slackListener) settleReviewModal(ctx context.Context, cb slackapi.InteractionCallback, requestRef string) {
	if cb.View.ID == "" || cb.View.CallbackID != interactionReviewModalCallbackID {
		return
	}
	logger := log.FromContext(ctx)
	updater, ok := l.api.(viewUpdater)
	if !ok {
		logger.Info("interaction review: this client cannot update a modal; the card stays open after the decision",
			"requestRef", requestRef, "clicker", cb.User.ID)
		return
	}
	if _, err := updater.UpdateViewContext(ctx, interactionReviewSentView(), "", cb.View.Hash, cb.View.ID); err != nil {
		logger.Info("interaction review: updating the modal after the decision failed (the decision was sent)",
			"requestRef", requestRef, "clicker", cb.User.ID, "err", err.Error())
	}
}
