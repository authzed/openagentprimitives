package channelkinds

import (
	"context"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// WebhookAdmissionReceiver is an OPTIONAL WebhookReceiver capability for a
// kind whose verified delivery cannot start a session on arrival, because
// whether it should depends on provider state that is not settled yet (the
// rest of a set of CI workflows finishing, for github). Such a delivery is
// persisted before it is acknowledged and admitted later, outside the request.
//
// Not to be confused with WebhookDeferralReporter. That one reports a delivery
// Translate declined, which starts nothing; this one holds a delivery
// Translate accepted until the kind says it is ready, superseded, or
// unrelated. Only the kind interprets readiness.
type WebhookAdmissionReceiver interface {
	// RequiresAdmission reports whether a translated delivery of this event,
	// on this Channel, must be admitted before it may start a session. Pure:
	// it is asked inside the webhook response.
	RequiresAdmission(ch *api.Channel, event string) bool

	// AdmitWebhook decides a persisted delivery against the provider. It may
	// perform I/O and is retried: an empty Ready with Done=false means "ask
	// again later", Done=true ends the delivery (admitted, superseded or
	// unrelated), and an error is retried with backoff.
	//
	// providerAPIBaseURL overrides the provider's API host, as it does for
	// WebhookDeferralReporter and TriggerStatusOptions: empty in production,
	// a stand-in server in a test.
	AdmitWebhook(ctx context.Context, ch *api.Channel, secrets WebhookSecrets, event string, body []byte, providerAPIBaseURL string) (WebhookAdmission, error)
}

// WebhookAdmission is AdmitWebhook's decision about one persisted delivery.
type WebhookAdmission struct {
	// Done ends the delivery: nothing further will be asked about it.
	Done bool
	// Reason says why, for whoever inspects the persisted record.
	Reason string
	// Ready are the sessions this delivery starts now. Usually none or one.
	Ready []AdmittedWebhook
	// HoldUntil, on an undecided result, asks the queue not to give the
	// delivery up before this time, even past its ordinary limit: the
	// receiver is waiting on something it knows takes longer (a draft pull
	// request being marked ready) and will finish the delivery itself, with a
	// visible answer, when its own limit passes. Zero leaves the ordinary
	// limit in force. The queue's retention still applies.
	HoldUntil time.Time
}

// AdmittedWebhook is one session an admitted delivery starts. It carries the
// context the receiver authenticated against the provider separately from the
// original signed delivery, which stays the audit record. The context is
// derived by the receiver, never by a model.
type AdmittedWebhook struct {
	ChannelKey  string
	MessageText string
	// ContextEvent and Context stand in for the delivery's event and body
	// wherever the session's trigger is read back (facts, slot instances, the
	// trigger owner, the origin link): the delivery that happened to complete
	// the set says little about what the session is for.
	ContextEvent string
	Context      []byte
	External     map[string]string
	// PreTurnAnnotations are stamped on the session at creation. The trigger
	// owner is not set here; it is derived from Context by the shared
	// TriggerOwnerAnnotations route.
	PreTurnAnnotations map[string]string
}
