// pkg/channels/channelkinds/slack/interaction_presence.go
//
// Who can see a public approval note.
//
// A request that posts a public note is offered from that note to every
// approver who is in the conversation, and by direct message to every
// approver who is not. Which is which has to be known BEFORE anything is
// sent, and Slack offers no free answer: the old delivery learned it as a
// side effect, by posting a private in-channel prompt and seeing whether
// Slack refused it.
//
// presenceFor answers it from the best source available, in order:
//
//  1. Slack itself (conversations.members), when the app has been granted the
//     permission to ask. Exact and current.
//  2. The directory sync's record of the channel's members, when one exists.
//     Only as current as the last sync.
//  3. Nothing. Nobody is known to be present.
//
// Every failure falls through to the next source and none fails the
// delivery. An approver no source lists is sent a direct message as well, so
// a MISSING answer only ever asks somebody twice.
//
// A WRONG answer is different, and only the directory can give one. Slack's
// answer is exact. The directory's can be stale: an approver who has left the
// channel since the last sync is still listed, is treated as present, and is
// NOT sent a direct message — while no longer able to see the note either.
// They are reached only if somebody else decides, or the request is raised
// again after a sync. That is the price of the fallback, accepted for an app
// that cannot ask Slack; granting it the permission removes it.
package slack

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	slackapi "github.com/slack-go/slack"
	corev1 "k8s.io/api/core/v1"

	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/sensitive"
	"github.com/authzed/openagentprimitives/pkg/platform/relsync"
)

// conversationMembersLister is the one Slack call presence needs. It is the
// same method, on the same client, that the directory sync pages a channel's
// membership with (fetchAllConversationMembers).
type conversationMembersLister interface {
	GetUsersInConversationContext(ctx context.Context, params *slackapi.GetUsersInConversationParameters) ([]string, string, error)
}

// presenceLookupTimeout bounds how long asking Slack may hold up a delivery.
// The lookup shares the directory sync's pacer, which waits rather than
// bursts, and a very large channel is many pages; past this the question is
// abandoned for the next source instead of leaving approvers unasked.
const presenceLookupTimeout = 5 * time.Second

// presenceScopeRetryAfter is how long a "this app may not ask" answer is
// believed before Slack is asked again. An app that was never granted the
// permission would otherwise spend one refused call, and one log line, on
// every approval; an app that has just been re-installed with it picks the
// permission up within this long.
const presenceScopeRetryAfter = 10 * time.Minute

// presenceSource names where a presence answer came from, for logs.
type presenceSource string

const (
	presenceFromSlack     presenceSource = "slack"
	presenceFromDirectory presenceSource = "directory"
	presenceUnknown       presenceSource = "none"
)

// channelPresence is who is known to be in one conversation, resolved once
// per request. The zero value knows nobody.
type channelPresence struct {
	source presenceSource
	// bySlackID holds Slack's own answer; byCanonical the directory's, which
	// records platform users rather than Slack ids. Only one is ever set.
	bySlackID   map[string]bool
	byCanonical map[string]bool
}

// has reports whether the approver is POSITIVELY known to be in the
// conversation. False for anybody the source does not list, and always false
// when no source answered.
func (p channelPresence) has(slackUserID string, canonical identity.CanonicalUserID) bool {
	switch p.source {
	case presenceFromSlack:
		return p.bySlackID[slackUserID]
	case presenceFromDirectory:
		return !canonical.IsZero() && p.byCanonical[canonical.String()]
	default:
		return false
	}
}

// isDirectConversation reports whether a Slack conversation id names a 1:1 or
// group direct message rather than a channel. By id prefix, the rule this
// package already uses (group_goals.go, thread_title.go): "D" is a 1:1 DM and
// "G" a group DM or legacy private group. Only "C…" is treated as a channel.
//
// A direct conversation never consults a membership source. In a 1:1 with the
// bot no other approver can be present, and a group DM would need a
// permission (mpim:read) this app does not ask for — so every approver there
// is reached by direct message.
func isDirectConversation(channelID string) bool {
	return strings.HasPrefix(channelID, "D") || strings.HasPrefix(channelID, "G")
}

// presenceScopeMisses remembers, per bot token, that Slack refused the
// membership call for want of permission. Process-wide because the answer is
// a property of the installed app, not of any one sender. Bounded by the
// number of distinct bot tokens this process serves.
var presenceScopeMisses = struct {
	mu    sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

func presenceScopeKnownMissing(fingerprint string, now time.Time) bool {
	presenceScopeMisses.mu.Lock()
	defer presenceScopeMisses.mu.Unlock()
	until, ok := presenceScopeMisses.until[fingerprint]
	if !ok {
		return false
	}
	if now.After(until) {
		delete(presenceScopeMisses.until, fingerprint)
		return false
	}
	return true
}

func rememberPresenceScopeMissing(fingerprint string, now time.Time) {
	presenceScopeMisses.mu.Lock()
	defer presenceScopeMisses.mu.Unlock()
	presenceScopeMisses.until[fingerprint] = now.Add(presenceScopeRetryAfter)
}

// isMissingScopeErr reports whether Slack refused a call because the app was
// not granted the permission it needs.
func isMissingScopeErr(err error) bool {
	var sre slackapi.SlackErrorResponse
	if errors.As(err, &sre) {
		return sre.Err == "missing_scope"
	}
	return err != nil && strings.Contains(err.Error(), "missing_scope")
}

// newConversationMembersLister builds the client presence asks Slack with,
// and the fingerprint its calls are paced and remembered under. It is the
// directory sync's own client factory over this channel's bot token, so the
// two share one implementation and one rate limiter.
//
// Returns a true nil interface when there is no token, or when a test
// transport is installed that does not answer this call — a test must never
// reach the real Slack API, so presence is then simply unanswered by Slack.
func newConversationMembersLister(sec *corev1.Secret) (conversationMembersLister, string) {
	if testClientOverride != nil {
		if c, ok := testClientOverride.(conversationMembersLister); ok {
			return c, "test-transport"
		}
		return nil, ""
	}
	if sec == nil {
		return nil, ""
	}
	tok := sec.Data[SecretKeyBotToken]
	if len(tok) == 0 {
		return nil, ""
	}
	return directoryClientFactory(relsync.SourceParams{Token: sensitive.NewSensitiveValue(tok)}), tokenFingerprint(tok)
}

// presenceFor resolves who is known to be in the session's conversation, for
// one request. Callers resolve it once and ask has per approver.
//
// It never returns an error: a source that cannot answer is logged, with the
// request, the channel and which source it was, and the next one is tried.
func (s *interactionSender) presenceFor(ctx context.Context, sess channelkinds.SessionInfo, requestRef string, logger logr.Logger) channelPresence {
	channelID := ""
	if sess.Channel != nil {
		channelID = sess.Channel.External["channel_id"]
	}
	if channelID == "" || isDirectConversation(channelID) {
		return channelPresence{source: presenceUnknown}
	}

	// 1. Slack, when this app may ask.
	if s.members != nil && !presenceScopeKnownMissing(s.membersFingerprint, time.Now()) {
		lookupCtx, cancel := context.WithTimeout(ctx, presenceLookupTimeout)
		ids, err := fetchAllConversationMembers(lookupCtx, s.members, s.membersFingerprint, channelID)
		cancel()
		if err == nil {
			present := make(map[string]bool, len(ids))
			for _, id := range ids {
				present[id] = true
			}
			return channelPresence{source: presenceFromSlack, bySlackID: present}
		}
		if isMissingScopeErr(err) {
			rememberPresenceScopeMissing(s.membersFingerprint, time.Now())
		}
		logger.Info("interaction sender: could not ask Slack who is in the channel; trying the directory",
			"requestRef", requestRef, "channel", channelID, "step", string(presenceFromSlack), "err", err.Error())
	}

	// 2. What the directory sync has recorded for this channel. A read of
	//    existing data only — nothing here starts or waits for a sync. An
	//    empty answer means no sync has covered the channel, which is "no
	//    answer", not "nobody is there".
	if s.deps.AuthzReader != nil {
		members, err := s.deps.AuthzReader.LookupSubjects(ctx, slackChannelResourceType+":"+channelID+"#member")
		switch {
		case err != nil:
			logger.Info("interaction sender: could not read the channel's recorded members; messaging approvers directly",
				"requestRef", requestRef, "channel", channelID, "step", string(presenceFromDirectory), "err", err.Error())
		case len(members) > 0:
			present := make(map[string]bool, len(members))
			for _, m := range members {
				present[strings.TrimPrefix(m, "user:")] = true
			}
			return channelPresence{source: presenceFromDirectory, byCanonical: present}
		}
	}

	// 3. Nobody is known to be present; every approver is messaged directly.
	return channelPresence{source: presenceUnknown}
}
