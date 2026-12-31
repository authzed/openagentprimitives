// Package outputbind resolves the dedicated output Channel for a role=input
// Channel, derives the outbound routing anchor from it, and — for an inbound
// that carried no human — derives the line that opens the thread that anchor
// points at. All three are the same question asked at different depths: where
// does this session's reply go, and what is the first thing anyone reads there.
//
// Two consumers share it: channelsd's inbound pipeline (which populates
// AgentSession.spec.outputChannel at session creation) and the Channel
// controller (which reports an unresolvable binding as Valid=False at apply
// time, so a misconfiguration surfaces on kubectl apply rather than when the
// cron fires).
package outputbind

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/registry"
)

var (
	// ErrNoOutputChannel: the AgentClass has no role=output Channel.
	ErrNoOutputChannel = errors.New("no role=output Channel bound to this AgentClass")
	// ErrAmbiguousOutputChannel: more than one role=output Channel matched.
	ErrAmbiguousOutputChannel = errors.New("multiple role=output Channels bound to this AgentClass")
	// ErrKindNoAnchor: the output Channel's kind cannot seed outbound routing.
	ErrKindNoAnchor = errors.New("output Channel's kind provides no outbound anchor")
)

// Resolve returns the single role=output Channel in namespace bound to
// agentClass.
//
// role=both is deliberately NOT a candidate. A role=both Channel is
// self-contained — it is both origin and destination — so treating it as an
// output target would conflate "serves itself" with "serves someone else's
// input", and would risk a cron digest landing in an interactive channel.
func Resolve(ctx context.Context, c client.Client, namespace, agentClass string) (*spiceboxv1alpha1.Channel, error) {
	var list spiceboxv1alpha1.ChannelList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("outputbind: list Channels in %q: %w", namespace, err)
	}
	var found *spiceboxv1alpha1.Channel
	for i := range list.Items {
		ch := &list.Items[i]
		if ch.Spec.AgentClass != agentClass || ch.Spec.Role != spiceboxv1alpha1.ChannelRoleOutput {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%w: agentClass %q in %q matches %q and %q",
				ErrAmbiguousOutputChannel, agentClass, namespace, found.Name, ch.Name)
		}
		found = ch
	}
	if found == nil {
		return nil, fmt.Errorf("%w: agentClass %q in %q", ErrNoOutputChannel, agentClass, namespace)
	}
	return found, nil
}

// ResolveForInput binds an installed output even when the input can publish its
// own trigger report. Only an absent output is optional in that case; ambiguous
// outputs and API failures remain configuration errors.
func ResolveForInput(ctx context.Context, c client.Client, input *spiceboxv1alpha1.Channel) (*spiceboxv1alpha1.Channel, error) {
	if input == nil {
		return nil, fmt.Errorf("outputbind: input Channel is required")
	}
	out, err := Resolve(ctx, c, input.Namespace, input.Spec.AgentClass)
	if errors.Is(err, ErrNoOutputChannel) && registry.PublishesTriggerReports(input) {
		return nil, nil
	}
	return out, err
}

// Anchor derives the initial outbound routing key and metadata from ch by
// delegating to its kind's optional OutboundAnchorProvider. Kind-specific
// config (slack's outputDefaults, and any future kind's equivalent) is read
// only inside the kind's own package.
func Anchor(ch *spiceboxv1alpha1.Channel) (string, map[string]string, error) {
	if ch == nil {
		return "", nil, fmt.Errorf("%w: nil Channel", ErrKindNoAnchor)
	}
	k, ok := registry.Get(ch.Spec.Kind)
	if !ok {
		return "", nil, fmt.Errorf("%w: kind %q is not registered", ErrKindNoAnchor, ch.Spec.Kind)
	}
	// Type-assert from the registry's interface value; never assign a
	// possibly-nil concrete pointer into an interface.
	provider, ok := k.(channelkinds.OutboundAnchorProvider)
	if !ok {
		return "", nil, fmt.Errorf("%w: kind %q does not implement OutboundAnchorProvider", ErrKindNoAnchor, ch.Spec.Kind)
	}
	// The kind's error names its own destination field; it is carried through
	// verbatim because it is what the operator reading the Channel's condition
	// has to act on.
	key, external, err := provider.OutboundAnchor(ch)
	if err != nil {
		return "", nil, fmt.Errorf("%w: Channel %q (kind %q): %v",
			ErrKindNoAnchor, ch.Name, ch.Spec.Kind, err)
	}
	return key, external, nil
}

// SessionOpening renders the line that opens the outbound thread of a session
// inbound on inputCh under channelKey, and reports whether there is one.
//
// It answers the other half of the question Anchor answers. Anchor says WHERE a
// session's reply goes; for a thread-per-session destination it can only name
// the channel, and the thread root is then whatever lands there first. For a
// human-initiated session that is right by construction — the person's own
// message is the root and already says what the session is about. For a session
// whose inbound carries no human there IS no such message, so the root becomes
// the agent's first output: a plan checklist, a status caption, a bare reply,
// posted into a fresh thread with nothing stating what it is about.
//
// So the two live together: the caller that seeds the anchor also seeds the
// line that will occupy it.
//
// Gated on registry.IsUserlessInput — the one predicate that answers "does this
// Channel's inbound carry a human", already keying several unrelated-looking
// rules. It takes the INPUT Channel, not the class's derived
// status.userlessInput, because the question here is about THIS session's
// origin: a class with both a webhook input and a Slack input has the derived
// bool set, and reading it would put a synthesized opening in front of a human's
// own message on the Slack side.
//
// The sentence itself comes from the trigger's kind (channelkinds.
// TriggerDescriber). Only the kind that wrote channelKey can read it back, and
// only it knows which of its Channel's fields name the thing that fired. A kind
// that does not implement it, or that declines this key, yields ok=false and the
// caller posts nothing — today's behaviour, which is a working thread rather
// than a broken one.
//
// event and body are the verified delivery as it crossed NATS
// (InboundEvent.DeliveryEvent / .RawDelivery) — empty for an inbound that was
// not a webhook — so the kind can say what the triggering thing IS, not merely
// which one it is. See TriggerDescriber for the trust contract on them.
func SessionOpening(inputCh *spiceboxv1alpha1.Channel, channelKey, event string, body []byte) (string, bool) {
	if inputCh == nil || !registry.IsUserlessInput(inputCh) {
		return "", false
	}
	k, ok := registry.Get(inputCh.Spec.Kind)
	if !ok {
		return "", false
	}
	// Type-assert from the registry's interface value; never assign a
	// possibly-nil concrete pointer into an interface.
	describer, ok := k.(channelkinds.TriggerDescriber)
	if !ok {
		return "", false
	}
	text, ok := describer.DescribeTrigger(inputCh, channelKey, event, body)
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

// HasSessionOpening reports whether sess was created with an opening line of
// its own — the one SessionOpening derived and the channelsd pipeline stamped
// on it (AnnotationSessionOpening).
//
// It is the question every consumer of an opening line has to ask, and it is
// asked of the SESSION, not of its input kind. A kind implementing
// TriggerDescriber says only that it can describe SOME triggers; whether it
// described this one depends on the Channel and the key — a bento Channel with
// no schedule, a github key that names no pull request — and on whether the
// session has a separate output to post the line on at all. All of that was
// decided once, at creation, and the annotation is its record. Asking the kind
// again by name would offer a session the tools for an opening it never got.
//
// A session created with spec.openingSummary (a goal run) has one too: the
// summary is posted as its opening and kept current the same way, so the agent
// gets the same tool to write the opening's body.
//
// A blank value counts as absent, matching SessionOpening, which never returns
// one.
func HasSessionOpening(sess *spiceboxv1alpha1.AgentSession) bool {
	if sess == nil {
		return false
	}
	return strings.TrimSpace(sess.Annotations[spiceboxv1alpha1.AnnotationSessionOpening]) != "" ||
		strings.TrimSpace(sess.Spec.OpeningSummary) != ""
}

// OpeningPresentation is the inspectable opening of a session created with
// spec.openingSummary and inline instructions (a goal run), as one value every
// surface renders: the summary, the agent's current line under it
// (status.pinnedMessage.body), the platform's details, and the exact
// instructions. Nil for any other session. Both the relay that posts the
// opening and a transcript that replays it build it here, so a reader sees the
// same opening either way.
func OpeningPresentation(sess *spiceboxv1alpha1.AgentSession) *channelevents.SessionOpening {
	if sess == nil || sess.Spec.OpeningSummary == "" || sess.Spec.Prompt.Inline == "" {
		return nil
	}
	o := &channelevents.SessionOpening{Summary: sess.Spec.OpeningSummary, Instructions: sess.Spec.Prompt.Inline}
	if p := sess.Status.PinnedMessage; p != nil {
		o.Body = p.Body
	}
	if d := sess.Spec.OpeningDetails; d != nil {
		details := &channelevents.SessionOpeningDetails{Purpose: d.Purpose, References: openingItems(d.References)}
		for _, s := range d.Sections {
			details.Sections = append(details.Sections, channelevents.SessionOpeningDetailSection{Heading: s.Heading, Items: openingItems(s.Items)})
		}
		o.Details = details
	}
	return o
}

func openingItems(in []spiceboxv1alpha1.SessionOpeningDetailItem) []channelevents.SessionOpeningDetailItem {
	if len(in) == 0 {
		return nil
	}
	out := make([]channelevents.SessionOpeningDetailItem, len(in))
	for i, it := range in {
		out[i] = channelevents.SessionOpeningDetailItem{Label: it.Label, Text: it.Text}
	}
	return out
}
