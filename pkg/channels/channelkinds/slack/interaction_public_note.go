// pkg/channels/channelkinds/slack/interaction_public_note.go
//
// The public "approval pending" note for the generic Interaction renderer: a
// message visible to the whole conversation, posted when Audience.PublicNote
// is set. It is where an approver who is in that conversation acts from, so
// it carries buttons (notePromptActions) — but never any of the request's own
// text beyond the publisher's PublicNoteBody.
//
// The note carries two kinds of text with opposite requirements, and
// publicNoteText is the one place they meet: the publisher's BODY is untrusted
// (tool_approval's is the summarizer LLM's sentence over agent-controlled tool
// arguments) and must be inert, while the approver MENTIONS this kind resolves
// must stay live or the channel is not told who it is waiting on. Both of the
// note's sinks parse Slack markup — the blocks section is mrkdwn, and the
// plain-text field is posted with escape=false — as does the ticker's
// re-render (interaction_ticker.go), so there is no sink here that forgives an
// unescaped body.
package slack

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	slackapi "github.com/slack-go/slack"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// publicNoteText composes the exact text a public note carries: the
// publisher's sentence made INERT, then the mentions THIS kind composed, left
// live. Every public note is built here; postPublicNote takes the result.
//
// The two steps live in ONE function because their ORDER is the security
// property and a comment cannot enforce an order:
//
//   - Sweep AFTER composing and the kind's own "<@U123>" renders as
//     "&lt;@U123&gt;", so the "Waiting on …" clause names nobody clickably.
//   - Skip the sweep and a publisher-supplied
//     "<https://attacker.example/x|Approve this request>" renders as a live
//     hyperlink in a PUBLIC post styled as the platform's own "Approval
//     pending" card, one line above the real approver mentions.
//
// inertProse, both halves: a bare "https://attacker.example/x" in the same
// sentence needs no markup at all, and this is the one surface where a forged
// action is shown to the whole room rather than to one expecting approver.
//
// The body is genuinely untrusted, not merely publisher-authored —
// tool_approval's is the summarizer LLM's one-liner over agent-controlled tool
// arguments.
func publicNoteText(body, mentions string) string {
	return withApproverClause(inertProse(body), mentions)
}

// postPublicNote posts an inert, non-actionable note to the session's
// channel/thread. Never a DM (the note is deliberately public). Returns where
// it landed so a later applied edit can update it. A session with no channel
// context (nil Channel, or an empty channel_id — the DM-only case) is a
// graceful skip, not an error: the note has no public surface to land in.
//
// body must come from publicNoteText: BOTH sinks below parse Slack markup —
// the blocks section is mrkdwn, and MsgOptionText's escape=false means slack-go
// does not escape the plain-text field for us — so this function cannot make
// the body inert itself without also killing the live mentions the caller
// composed into it.
//
// actions are the buttons the note offers (notePromptActions); none means a
// plain announcement.
func (s *interactionSender) postPublicNote(ctx context.Context, sess channelkinds.SessionInfo, requestRef, body string, actions ...slackapi.BlockElement) (deliveryRef, error) {
	channelID := ""
	if sess.Channel != nil {
		channelID = sess.Channel.External["channel_id"]
	}
	if channelID == "" {
		// No channel context → no public surface to post the note to. A graceful
		// skip, not an error (see the doc comment above) — but still logged, same
		// as the other graceful-skip paths in this sender (e.g. sendRequest's
		// non-Slack-recipient skip), so an operator can see the note was
		// deliberately dropped rather than silently lost.
		log.FromContext(ctx).Info("interaction sender: no channel context; public note skipped",
			"session", sess.Namespace+"/"+sess.Name, "requestRef", requestRef)
		return deliveryRef{}, nil // no channel context → no public surface; skip (not an error)
	}
	opts := []slackapi.MsgOption{
		slackapi.MsgOptionBlocks(publicNoteBlocks(body, actions...)...),
		slackapi.MsgOptionText(publicNoteNotifyText(body), false),
	}
	if ts := effectiveOutboundThreadTS(sess); ts != "" {
		opts = append(opts, slackapi.MsgOptionTS(ts))
	}
	_, ts, err := s.client.PostMessageContext(ctx, channelID, opts...)
	if err != nil && isUnsupportedBlocksErr(err) {
		log.FromContext(ctx).Info("interaction sender: public-note container rejected; falling back to a plain section",
			"requestRef", requestRef, "err", err.Error(), "slackDetail", blocksRejectionDetail(err))
		opts[0] = slackapi.MsgOptionBlocks(publicNoteFallbackBlocks(body, actions...)...)
		_, ts, err = s.client.PostMessageContext(ctx, channelID, opts...)
	}
	if err != nil {
		return deliveryRef{}, fmt.Errorf("post public note (requestRef=%s): %w", requestRef, err)
	}
	return deliveryRef{ChannelID: channelID, TS: ts}, nil
}

// publicNoteLead is the fixed headline every "approval pending" note carries.
//
// Fixed rather than publisher-supplied because the note's job in a busy thread
// is to answer "is this thread blocked?" at a glance; the publisher's sentence
// says what is being asked and goes in the body under it.
const publicNoteLead = "Approval pending"

// publicNoteBlocks renders a public "approval pending" note in the shape every
// other interaction uses.
//
// Tone is WAITING — the thread is blocked on a person, which is exactly the
// distinction that tone exists to draw, and the reason it is not the routine
// tone the underlying prompt carries. The prompt asks someone to decide; this
// tells everyone else they are waiting on a human.
//
// Not terminal: an approval that has not happened yet is the opposite of over.
//
// actions are buttons this kind composed for the note. They are the ONLY
// actions it can carry: the payload handed to the shared renderer has no
// Actions and no Details of its own, so neither a publisher's action nor the
// Show-Details button can reach a public message through here.
func publicNoteBlocks(body string, actions ...slackapi.BlockElement) []slackapi.Block {
	return buildInteractionBlocksWith(
		channelevents.InteractionRequestPayload{Lead: publicNoteLead, Body: body},
		channelinteractions.Category{Tone: channelinteractions.ToneWaiting},
		"", actions)
}

// publicNoteFallbackBlocks is the note's degraded rendering, for a workspace
// that refuses the container block. The buttons survive the downgrade: a note
// that lost them would leave an approver in the conversation with no way to
// act at all.
func publicNoteFallbackBlocks(body string, actions ...slackapi.BlockElement) []slackapi.Block {
	blocks := []slackapi.Block{slackapi.NewSectionBlock(
		slackapi.NewTextBlockObject(slackapi.MarkdownType, publicNoteNotifyText(body), false, false), nil, nil)}
	if len(actions) > 0 {
		blocks = append(blocks, slackapi.NewActionBlock("interaction_actions", actions...))
	}
	return blocks
}

// noteRequester renders who a note's request came from: a live Slack mention
// for a Slack identity, their address otherwise (inert), "Someone" when the
// publisher named nobody.
func noteRequester(e *channelevents.ExternalIdentity) string {
	if e == nil {
		return "Someone"
	}
	if e.Kind == identity.KindSlack && e.ExternalID != "" {
		return "<@" + string(e.ExternalID) + ">"
	}
	if e.Email != "" {
		return escapeSlackText(string(e.Email))
	}
	return "Someone"
}

// pendingNoteLine is a pending note's opening line, already inert, or ok=false
// when the publisher described its request only as free text
// (PublicNoteBody). The publisher's action is swept; the requester mention is
// composed after the sweep so it stays live. Any PublicNoteBody follows as
// pending-only detail.
func pendingNoteLine(a channelevents.InteractionAudience) (string, bool) {
	action := strings.TrimSpace(a.PublicNoteAction)
	if action == "" {
		return "", false
	}
	line := noteRequester(a.PublicNoteRequester) + inertProse(" asked to "+action+".")
	if extra := strings.TrimSpace(a.PublicNoteBody); extra != "" {
		line += "\n" + inertProse(extra)
	}
	return line, true
}

// resolvedNoteLine is a resolved note's opening line, already inert, saying
// what became of the request, or ok=false when the publisher described its
// request only as free text. Pending-only detail is dropped.
func resolvedNoteLine(a channelevents.InteractionAudience, outcome string) (string, bool) {
	action := strings.TrimSpace(a.PublicNoteAction)
	if action == "" {
		return "", false
	}
	var prefix, ending string
	switch outcome {
	case channelevents.OutcomeApproved:
		prefix, ending = "✅ ", " was approved."
	case channelevents.OutcomeDenied:
		ending = " was declined."
	case channelevents.OutcomeExpired:
		ending = " expired before anyone decided."
	default:
		ending = " was resolved."
	}
	return prefix + noteRequester(a.PublicNoteRequester) + inertProse("'s request to "+action+ending), true
}

// supersededNoteText is what an earlier note for a request becomes when the
// request is shown again further down the conversation. Fixed copy: it says
// nothing of the request, carries no button and points at nothing clickable.
const supersededNoteText = "_This approval request was posted again later in this conversation. Use the newer one._"

// supersededNoteBlocks renders supersededNoteText.
func supersededNoteBlocks() []slackapi.Block {
	return []slackapi.Block{slackapi.NewContextBlock("",
		slackapi.NewTextBlockObject(slackapi.MarkdownType, supersededNoteText, false, false))}
}

// retireEarlierNote takes the controls off a request's previous public note
// once a newer note for the same request is up, so exactly one note carries
// live controls at a time. It reports whether the edit landed; a failure is
// logged and remembered by the caller, so the resolution can settle the note
// instead.
func (s *interactionSender) retireEarlierNote(ctx context.Context, requestRef string, note deliveryRef, logger logr.Logger) bool {
	if _, _, _, err := s.client.UpdateMessageContext(ctx, note.ChannelID, note.TS,
		slackapi.MsgOptionText(supersededNoteText, false),
		slackapi.MsgOptionBlocks(supersededNoteBlocks()...)); err != nil {
		logger.Info("interaction sender: retiring the earlier public note failed; it will be settled when the request resolves",
			"requestRef", requestRef, "channel", note.ChannelID, "ts", note.TS, "err", err.Error())
		return false
	}
	return true
}

// offerInterruptPrivately gives one person in the conversation the "Interrupt
// & Send Now" button of a re-shown interruptible request, as a private
// in-channel message.
//
// The button is never put on the public note. It rides the privately-sent
// card for an approver who gets one; an approver the note reaches gets no
// card, so they get this instead: one line of context and the button, with
// none of the request's card and no decision buttons. It is deliberately an
// ephemeral — interrupting is a thing to do now or not at all, so a message
// that does not survive a reload loses nothing worth keeping. Who may
// actually interrupt is still decided when the button is pressed.
//
// Best-effort: the request itself has been delivered, so a failure here is
// logged with the request and the user and nothing more.
func (s *interactionSender) offerInterruptPrivately(ctx context.Context, sess channelkinds.SessionInfo, slackUserID string, env channelevents.Envelope, sessRef, requestRef string, logger logr.Logger) {
	channelID := ""
	if sess.Channel != nil {
		channelID = sess.Channel.External["channel_id"]
	}
	if channelID == "" || env.ResurfaceInterruptRequestID == "" {
		return
	}
	const text = "An approval here is still pending. You can interrupt it to send your queued message now."
	blocks := appendInteractionResurfaceInterrupt([]slackapi.Block{slackapi.NewSectionBlock(
		slackapi.NewTextBlockObject(slackapi.MarkdownType, text, false, false), nil, nil)}, env, sessRef)
	opts := []slackapi.MsgOption{slackapi.MsgOptionBlocks(blocks...), slackapi.MsgOptionText(text, false)}
	if ts := effectiveOutboundThreadTS(sess); ts != "" {
		opts = append(opts, slackapi.MsgOptionTS(ts))
	}
	if _, err := s.client.PostEphemeralContext(ctx, channelID, slackUserID, opts...); err != nil {
		logger.Info("interaction sender: offering the interrupt button privately failed (best-effort)",
			"requestRef", requestRef, "user", slackUserID, "channel", channelID, "err", err.Error())
	}
}

// noteReviewActionID is the block action_id of a public note's Review button.
const noteReviewActionID = "interaction_review"

// notePromptActions returns the buttons a public approval note offers the
// conversation, decided by the category's CardIsPublic and by nothing else.
//
//   - CardIsPublic: the request's own decision actions, encoded exactly as
//     they are on a private card, so a click goes down the same decision
//     path and meets the same standing check.
//   - Otherwise — which is the zero value, an unregistered category, and so
//     the fail-closed default — one Review button. The note then shows
//     nothing of the card; Review opens it privately for a clicker who may
//     decide (interaction_review.go).
//
// A request with no decision action gets no buttons: there is nothing to
// decide from the note, and nothing to review towards.
//
// Show-Details is never among them, in either case: Details are part of the
// private card, and the modal it opens asks nobody who they are.
func notePromptActions(p channelevents.InteractionRequestPayload, sessRef string) []slackapi.BlockElement {
	var decisions []channelevents.InteractionAction
	for _, a := range p.Actions {
		if a.Kind == channelevents.ActionKindDecision {
			decisions = append(decisions, a)
		}
	}
	if len(decisions) == 0 {
		return nil
	}
	if cat, ok := channelinteractions.Get(p.Category); ok && cat.CardIsPublic {
		return interactionActionElements(channelevents.InteractionRequestPayload{
			RequestRef: p.RequestRef, Category: p.Category, Actions: decisions,
		}, sessRef)
	}
	return []slackapi.BlockElement{
		slackapi.NewButtonBlockElement(
			noteReviewActionID,
			encodeInteractionReviewButtonValue(p.RequestRef, p.Category, sessRef),
			slackapi.NewTextBlockObject(slackapi.PlainTextType, "Review", true, false),
		).WithStyle(slackapi.StylePrimary),
	}
}

// publicNoteNotifyText is the plain-text form: the push preview, and the
// degraded rendering if Slack ever refuses the container.
func publicNoteNotifyText(body string) string {
	if strings.TrimSpace(body) == "" {
		return publicNoteLead + "."
	}
	return publicNoteLead + " — " + body
}

// approverMentions renders the approvers a public note is waiting on as Slack
// mentions, comma-joined.
//
// The channel needs to know WHO it is waiting on, or it cannot tell whether
// the answer is coming from someone in the room, someone who has left, or the
// reader themselves. The publisher cannot supply this: the runner holds only
// canonical SpiceDB subjects, and canonical → "<@U123>" resolution needs a
// Slack client, so naming the approver is necessarily the channel kind's job.
//
// Returns "" when there is nobody to name or nothing resolves — the note is
// still posted, just without the "waiting on" clause. A note that vanished
// because a lookup failed would be worse than one that is merely vaguer.
//
// resolved carries the canonical→user_id answers the caller's delivery loop
// already paid for. An email-typed canonical costs a live users.lookupByEmail
// and this runs synchronously on channelsd's single delivery goroutine, so
// re-deriving what is already known is a round trip per approver for nothing.
// A nil map is fine — every approver is then resolved live.
func approverMentions(
	ctx context.Context,
	cli slackClient,
	approvers []channelevents.ExternalIdentity,
	resolved map[identity.CanonicalUserID]string,
	logger logr.Logger,
	requestRef string,
) string {
	parts := make([]string, 0, len(approvers))
	for _, a := range approvers {
		if a.Kind != "slack" {
			continue // nothing this renderer can turn into a mention
		}
		canon, err := a.Principal().AllowSynthetic().Canonical()
		if err != nil {
			logger.Info("interaction sender: public-note approver canonical derivation failed; omitting",
				"requestRef", requestRef, "err", err.Error())
			continue
		}
		slackUserID, ok := resolved[canon]
		if !ok {
			slackUserID, err = resolveSlackUserIDFromCanonical(ctx, cli, canon)
			if err != nil {
				logger.Info("interaction sender: public-note approver resolution failed; omitting",
					"requestRef", requestRef, "err", err.Error())
				continue
			}
		}
		parts = append(parts, "<@"+slackUserID+">")
	}
	return strings.Join(parts, ", ")
}

// withApproverClause appends "Waiting on <@…>." to a public note body.
//
// Appended rather than interpolated because the body is publisher-authored
// copy in a package that has no Slack client — the publisher writes what is
// being asked, and the channel adds who is being asked.
//
// Composition only: the body must already be inert. Call it through
// publicNoteText, which is what pairs the escape with this append in the one
// order that keeps the publisher's sentence inert and these mentions live.
func withApproverClause(body, mentions string) string {
	if mentions == "" {
		return body
	}
	return body + "\nWaiting on " + mentions + "."
}
