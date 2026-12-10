package bento

import (
	"strings"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// Compile-time check: Kind satisfies the optional trigger-describer interface.
var _ channelkinds.TriggerDescriber = Kind{}

// DescribeTrigger names the schedule a session was started by, for the opening
// line of the thread its reply lands in.
//
// A cron tick carries no message from a person, so the outbound thread would
// otherwise be rooted by whatever the agent emits first. For a run that sends
// one reply that is the whole problem: the reply becomes the root, nothing is
// ever posted under it, and every scheduled run reads as a bare message in the
// channel with no thread and nowhere for its progress status to attach.
//
// WHICH schedule comes from the Channel, not the key. That is the reverse of
// the github kind and deliberate: there, one Channel serves many pull requests
// and the key says which. Here the Channel IS the schedule — one generate
// block, one interval — and the key only tells firings apart (a per-tick
// nanosecond stamp, or whatever a mapping forced through `routing_key`), so
// it names nothing a reader wants and is never parsed.
//
// event and body are unused: a tick is not a webhook and delivers neither.
//
// The interval is rendered as the operator wrote it. It is a Bento interval
// string — a duration or a cron expression — and restating it in prose would
// mean parsing a grammar this package only hands through.
func (Kind) DescribeTrigger(ch *spiceboxv1alpha1.Channel, _, _ string, _ []byte) (string, bool) {
	if ch == nil || ch.Spec.Bento == nil || ch.Spec.Bento.Generate == nil || ch.Name == "" {
		// Not a schedule this kind can name. Refused rather than guessed at:
		// the caller posts nothing and the thread roots on the agent's first
		// output, exactly as before this method existed.
		return "", false
	}
	text := "Scheduled run of " + ch.Name
	if interval := strings.TrimSpace(ch.Spec.Bento.Generate.Interval); interval != "" {
		text += " (" + interval + ")"
	}
	return text, true
}
