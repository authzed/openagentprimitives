// pkg/channels/channelkinds/slack/click_reply.go
//
// Private replies to a click on an approval: the answer a person gets when
// their click on a note, a review modal or a directly-sent card could not do
// what they asked.
//
// They are posted with chat.postEphemeral to the clicker, in the conversation
// and thread the click came from. A reply through the click's response_url
// looks equivalent but is not: for a click on a message inside a thread,
// Slack shows a response_url ephemeral at channel level, outside the thread
// the person is looking at, so from where they are the click appears to do
// nothing. The response_url is kept as the fallback for when the clicked
// conversation is not known.
//
// Each reply is drawn as a small card in the approval cards' own shape — a
// tone chip and a short title over one sentence — with a plain-text copy for
// notifications.
package slack

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	slackapi "github.com/slack-go/slack"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
)

// clickTarget is where a click happened: the conversation, and the thread
// when the clicked message is a reply inside one. ThreadTS is empty for a
// message at the top level of its conversation, including a thread's own
// parent, so a reply lands beside the message that was clicked.
type clickTarget struct {
	ChannelID string `json:"c,omitempty"`
	ThreadTS  string `json:"t,omitempty"`
}

// clickTargetOf reads where a block_actions click happened. A click inside a
// modal has no conversation of its own and yields the zero target.
func clickTargetOf(cb slackapi.InteractionCallback) clickTarget {
	channelID := cb.Container.ChannelID
	if channelID == "" {
		channelID = cb.Channel.ID
	}
	if channelID == "" {
		return clickTarget{}
	}
	messageTS := cb.Container.MessageTs
	if messageTS == "" {
		messageTS = cb.Message.Timestamp
	}
	threadTS := cb.Container.ThreadTs
	if threadTS == "" {
		threadTS = cb.Message.ThreadTimestamp
	}
	if threadTS == messageTS {
		// The clicked message is the thread's parent, shown at the top level.
		threadTS = ""
	}
	return clickTarget{ChannelID: channelID, ThreadTS: threadTS}
}

// clickReply is one private reply: a short title, one sentence, and the tone
// that colours the chip.
type clickReply struct {
	Title string
	// Body is mrkdwn this package composed. Anything in it that came from
	// elsewhere must already be inert; a mention composed here may stay live.
	Body string
	Tone channelinteractions.Tone
}

// blocks draws the reply as a small card in the approval cards' shape.
func (r clickReply) blocks() []slackapi.Block {
	return buildInteractionBlocks(channelevents.InteractionRequestPayload{Lead: r.Title, Body: r.Body},
		channelinteractions.Category{Tone: r.Tone}, "")
}

// fallbackBlocks is the reply for a workspace that refuses the container.
func (r clickReply) fallbackBlocks() []slackapi.Block {
	return []slackapi.Block{slackapi.NewSectionBlock(
		slackapi.NewTextBlockObject(slackapi.MarkdownType, "*"+escapeSlackText(r.Title)+"*\n"+r.Body, false, false), nil, nil)}
}

// text is the plain copy notifications show.
func (r clickReply) text() string {
	return r.Title + " — " + r.Body
}

// responseURLPoster posts a JSON body to a click's response_url.
type responseURLPoster func(ctx context.Context, url string, body any) error

// deliverClickReply sends reply privately to userID where the click happened.
//
// With the conversation known it is a chat.postEphemeral there, in the
// clicked thread when there is one; a workspace that refuses the card's block
// gets the plain section instead. Failing that, or with no conversation, it
// goes to responseURL. Which way it went, and any failure, is logged with the
// request and the user. It returns an error only when nothing reached them.
func deliverClickReply(ctx context.Context, cli slackClient, post responseURLPoster, target clickTarget,
	userID, responseURL string, reply clickReply, logger logr.Logger, requestRef string) error {
	if cli != nil && target.ChannelID != "" && userID != "" {
		blocks := reply.blocks()
		post := func(blocks []slackapi.Block) error {
			opts := []slackapi.MsgOption{slackapi.MsgOptionBlocks(blocks...), notifyOption(reply.text())}
			if target.ThreadTS != "" {
				opts = append(opts, slackapi.MsgOptionTS(target.ThreadTS))
			}
			_, err := cli.PostEphemeralContext(ctx, target.ChannelID, userID, opts...)
			return err
		}
		err := post(blocks)
		if err != nil && isUnsupportedBlocksErr(err) {
			err = post(reply.fallbackBlocks())
		}
		if err == nil {
			logger.Info("slack: private reply to a click sent in its conversation",
				"requestRef", requestRef, "user", userID, "channel", target.ChannelID,
				"thread", target.ThreadTS, "path", "ephemeral")
			return nil
		}
		logger.Info("slack: private reply to a click could not be posted in its conversation; trying its response_url",
			"requestRef", requestRef, "user", userID, "channel", target.ChannelID, "err", err.Error())
	}
	if responseURL == "" || post == nil {
		logger.Info("slack: private reply to a click has nowhere to go; the clicker is left without an answer",
			"requestRef", requestRef, "user", userID, "title", reply.Title)
		return fmt.Errorf("private reply to a click (requestRef=%s, user=%s): no conversation and no response_url", requestRef, userID)
	}
	if err := post(ctx, responseURL, map[string]any{
		"replace_original": false, "response_type": "ephemeral",
		"text": escapeSlackText(reply.text()), "blocks": reply.blocks(),
	}); err != nil {
		logger.Info("slack: private reply to a click through its response_url failed",
			"requestRef", requestRef, "user", userID, "err", err.Error())
		return fmt.Errorf("private reply to a click (requestRef=%s, user=%s): %w", requestRef, userID, err)
	}
	logger.Info("slack: private reply to a click sent through its response_url",
		"requestRef", requestRef, "user", userID, "path", "response_url")
	return nil
}

// The replies. Each says what happened in a title and, where it helps, what
// to do next in one sentence. None of the ones a person without standing can
// receive says anything about the request itself.
var (
	replyCannotReview = clickReply{
		Title: "You can't review this request",
		Body:  "Only the people who can approve it can open it.",
		Tone:  channelinteractions.ToneDegraded,
	}
	replyCannotDecide = clickReply{
		Title: "You can't decide this request",
		Body:  "Only the people who can approve it can approve or deny it.",
		Tone:  channelinteractions.ToneDegraded,
	}
	replyReviewCheckFailed = clickReply{
		Title: "Couldn't open this request",
		Body:  "Checking whether you can review it didn't work this time. Please click Review again.",
		Tone:  channelinteractions.ToneDegraded,
	}
	replyReviewUnavailable = clickReply{
		Title: "Can't open this request here",
		Body:  "It can't be opened from this message right now. Ask an approver who received it directly.",
		Tone:  channelinteractions.ToneDegraded,
	}
	replyNoLongerAvailable = clickReply{
		Title: "This request is no longer available",
		Body:  "It can't be reviewed here any more. Ask the requester to send it again.",
		Tone:  channelinteractions.ToneHousekeeping,
	}
	replyOpenFailed = clickReply{
		Title: "Couldn't open this request",
		Body:  "Something went wrong showing it. Please click Review again.",
		Tone:  channelinteractions.ToneDegraded,
	}
	replyNotRecorded = clickReply{
		Title: "Your choice wasn't recorded",
		Body:  "The agent couldn't be reached. Please try again.",
		Tone:  channelinteractions.ToneDegraded,
	}
)

// rejectionReply is the private reply for a refused click, from the decision
// pipe's verdict on it.
//
// The pipe tells a clicker anything about the request's state only after
// they have passed its standing check, and this keeps the other side of that
// bargain: a not_authorized refusal gets one fixed reply, whatever reason the
// pipe gave, because those reasons are its own wording for what it found.
// reviewing picks the review wording over the decision wording.
func rejectionReply(class, reason string, originalDecider *channelevents.ExternalIdentity, originalOutcome string, reviewing bool) clickReply {
	switch class {
	case "not_authorized":
		if reviewing {
			return replyCannotReview
		}
		return replyCannotDecide
	case "already_resolved":
		who := "someone else"
		if m := appliedDeciderMention(originalDecider); m != "" {
			who = m
		}
		body := "It was already decided by " + who
		if o := strings.TrimSpace(originalOutcome); o != "" {
			body = "It was already " + inertProse(strings.ToLower(o)) + " by " + who
		}
		return clickReply{Title: "Already decided", Body: body + ".", Tone: channelinteractions.ToneHousekeeping}
	case "expired":
		return clickReply{Title: "This request expired",
			Body: "It wasn't decided in time, so nothing was applied.", Tone: channelinteractions.ToneWaiting}
	case "no_longer_open":
		return clickReply{Title: "This request is closed",
			Body: "It is no longer open, so nothing was applied.", Tone: channelinteractions.ToneHousekeeping}
	case "category_mismatch":
		return clickReply{Title: "This button is out of date",
			Body: "The request it belonged to has changed. Use the newest one.", Tone: channelinteractions.ToneHousekeeping}
	}
	body := strings.TrimSpace(reason)
	if body == "" {
		body = "Your click could not be applied."
	} else {
		body = inertProse(body)
		if !strings.HasSuffix(body, ".") {
			body += "."
		}
		body = strings.ToUpper(body[:1]) + body[1:]
	}
	return clickReply{Title: "Your decision couldn't be applied", Body: body, Tone: channelinteractions.ToneDegraded}
}

// clickTargetTTL is how long the conversation of a decision click is
// remembered for its reply. A response_url is good for about thirty minutes,
// and no reply arrives later than that.
const clickTargetTTL = 35 * time.Minute

// clickTargetMax bounds the remembered conversations. A click that is
// accepted gets no reply and is never looked up, so its entry ages out.
const clickTargetMax = 2000

// clickTargets remembers, by the response_url a decision carries, where the
// click was made, so the reply to a refused decision — rendered later, by the
// sender, from the pipe's verdict — can be posted in that conversation and
// thread. In-process and best-effort: a miss falls back to the response_url.
type clickTargets struct {
	mu      sync.Mutex
	entries map[string]clickTargetEntry
}

type clickTargetEntry struct {
	target clickTarget
	at     time.Time
}

func (c *clickTargets) remember(responseURL string, target clickTarget, now time.Time) {
	if responseURL == "" || target.ChannelID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]clickTargetEntry{}
	}
	if len(c.entries) >= clickTargetMax {
		for k, e := range c.entries {
			if now.Sub(e.at) > clickTargetTTL {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= clickTargetMax {
			var oldestKey string
			var oldest time.Time
			for k, e := range c.entries {
				if oldestKey == "" || e.at.Before(oldest) {
					oldestKey, oldest = k, e.at
				}
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[responseURL] = clickTargetEntry{target: target, at: now}
}

// take returns and forgets where the click carrying responseURL was made.
func (c *clickTargets) take(responseURL string, now time.Time) (clickTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[responseURL]
	if !ok {
		return clickTarget{}, false
	}
	delete(c.entries, responseURL)
	if now.Sub(e.at) > clickTargetTTL {
		return clickTarget{}, false
	}
	return e.target, true
}
