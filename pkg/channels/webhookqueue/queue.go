// Package webhookqueue durably parks verified webhook deliveries before session
// creation. Provider readiness is an optional receiver capability; this package
// never interprets provider payloads or agent policy.
package webhookqueue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkey"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/registry"
	"github.com/go-logr/logr"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const queueLabel = "agentprimitives.authzed.com/webhook-queue"
const channelUIDAnnotation = "agentprimitives.authzed.com/webhook-channel-uid"
const retention = 14 * 24 * time.Hour

// maxPending is how long a delivery may stay undecided — waiting on the
// provider, or failing to reach it — before it is finished without starting a
// session. Much shorter than retention, which only says how long the record is
// kept to be inspected.
//
// A day, from what a CI run plausibly takes: a GitHub-hosted job is stopped at
// six hours, so a day covers the slowest job, a queue ahead of it, and a rerun.
// Giving up loses nothing a later event would not repair: the run that
// finishes LAST delivers its own completion, and its admission re-reads every
// prerequisite from the provider. Waiting here only covers a final
// completion that was never delivered.
const maxPending = 24 * time.Hour

// Retry spacing for a delivery that is not decided yet, whether because the
// provider said "not yet" or because asking it failed. It doubles from the
// first value to the second and stays there, so a delivery is asked about a
// few times in its first minutes and every quarter hour after that: about a
// hundred times over maxPending, rather than every tick of the poll.
const (
	firstRetryDelay = 30 * time.Second
	maxRetryDelay   = 15 * time.Minute
)

// retryDelay is the wait before the nth consecutive undecided attempt (n >= 1).
func retryDelay(n int32) time.Duration {
	delay := firstRetryDelay
	for i := int32(1); i < n && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	return min(delay, maxRetryDelay)
}

// Enqueue must be called only after provider authentication and translation.
// Success means the raw delivery is durable before the HTTP endpoint accepts it.
//
// deliveryID is the provider's own identifier for this delivery (github's
// X-GitHub-Delivery), recorded so a log line can be matched to the provider's
// delivery log. Optional; a redelivery of the same body keeps the first.
func Enqueue(ctx context.Context, cli client.Client, ch *api.Channel, event, deliveryID string, body []byte) error {
	if len(body) > 512<<10 {
		return fmt.Errorf("deferred webhook exceeds 512 KiB durable limit")
	}
	identity := string(ch.UID) + "\x00" + event + "\x00" + string(body)
	record := &api.WebhookAdmission{ObjectMeta: meta.ObjectMeta{Namespace: ch.Namespace, Name: objectName("delivery", identity), Labels: map[string]string{queueLabel: "delivery"}, OwnerReferences: []meta.OwnerReference{{APIVersion: api.SchemeGroupVersion.String(), Kind: "Channel", Name: ch.Name, UID: ch.UID}}}, Spec: api.WebhookAdmissionSpec{RecordType: "delivery", ChannelName: ch.Name, ChannelUID: ch.UID, Event: event, DeliveryID: deliveryID, Body: body, EnqueuedAt: meta.Now()}}
	err := cli.Create(ctx, record)
	if err == nil {
		return nil
	}
	if !kerrors.IsAlreadyExists(err) {
		return fmt.Errorf("persist deferred webhook: %w", err)
	}
	// The same body was enqueued before. That is a redelivery, and answering
	// it is still correct; but a record that already finished will not be
	// looked at again, so say so rather than accept it in silence.
	var existing api.WebhookAdmission
	if getErr := cli.Get(ctx, client.ObjectKeyFromObject(record), &existing); getErr != nil {
		logr.FromContextOrDiscard(ctx).Info("deferred webhook redelivered; could not read the existing record to say whether it is finished",
			"namespace", record.Namespace, "record", record.Name, "deliveryID", deliveryID, "err", getErr.Error())
		return nil
	}
	if existing.Status.Phase == "done" {
		logr.FromContextOrDiscard(ctx).Info("deferred webhook redelivered after its record finished; it will not be admitted again (re-run the workflow to start a new admission)",
			"namespace", existing.Namespace, "record", existing.Name, "deliveryID", deliveryID, "firstDeliveryID", existing.Spec.DeliveryID, "reason", existing.Status.Reason)
	}
	return nil
}
func objectName(kind, key string) string {
	sum := sha256.Sum256([]byte(key))
	return "webhook-" + kind + "-" + hex.EncodeToString(sum[:])[:40]
}

// Queue uses status resource versions as leases across channelsd replicas.
// Cohort claims are separate from delivery records because several independent
// provider completions can become ready for the same immutable revision.
type Queue struct {
	Client  client.Client
	Logger  logr.Logger
	Admit   func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error)
	Deliver func(context.Context, channelkinds.InboundEvent) error
	Now     func() time.Time
	// ProviderAPIBaseURL overrides the provider's API host for admission.
	// Empty in production; a test points it at a stand-in.
	ProviderAPIBaseURL string
	// Receiver resolves a Channel's webhook receiver. Nil in production, where
	// the channel-kind registry answers; a test supplies its own.
	Receiver func(*api.Channel) (channelkinds.WebhookReceiver, bool)
}

// receiver is the one route from a Channel to its kind's webhook receiver, so
// admission and the trigger-owner derivation ask the same object.
func (q *Queue) receiver(ch *api.Channel) (channelkinds.WebhookReceiver, bool) {
	if q.Receiver != nil {
		return q.Receiver(ch)
	}
	kind, ok := registry.Get(ch.Spec.Kind)
	if !ok {
		return nil, false
	}
	recv := kind.WebhookReceiver(channelkinds.Deps{K8sClient: q.Client})
	return recv, recv != nil
}

func (q *Queue) Run(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := q.Process(ctx); err != nil {
			q.Logger.Info("deferred webhook processing failed", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// listPageSize bounds how many records, bodies included, one Process holds in
// memory at a time. A body is at most 512 KiB, so a page is at most ~25 MiB
// even when every record on it is at the limit.
const listPageSize = 50

// Process walks every record a page at a time, finishing each page before
// fetching the next, so memory is bounded by one page however many records
// the cluster holds. A continue token that expires mid-walk returns its error;
// the next tick starts over, and records already handled are skipped then by
// phase or lease.
func (q *Queue) Process(ctx context.Context) error {
	var errs []error
	cont := ""
	for {
		var records api.WebhookAdmissionList
		if err := q.Client.List(ctx, &records, client.Limit(listPageSize), client.Continue(cont)); err != nil {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, q.processPage(ctx, records.Items))
		cont = records.Continue
		if cont == "" {
			return errors.Join(errs...)
		}
	}
}

func (q *Queue) processPage(ctx context.Context, items []api.WebhookAdmission) error {
	var errs []error
	for i := range items {
		record := &items[i]
		if q.now().Sub(record.Spec.EnqueuedAt.Time) > retention {
			q.Logger.Info("deferred webhook retention expired", "namespace", record.Namespace, "record", record.Name, "phase", record.Status.Phase, "reason", record.Status.Reason)
			if err := q.Client.Delete(ctx, record); err != nil && !kerrors.IsNotFound(err) {
				errs = append(errs, err)
			}
			continue
		}
		if record.Spec.RecordType != "delivery" || record.Status.Phase == "done" {
			continue
		}
		claimed, err := q.claim(ctx, record)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !claimed {
			continue
		}
		previousReason := record.Status.Reason
		logger := q.Logger.WithValues("namespace", record.Namespace, "record", record.Name, "deliveryID", record.Spec.DeliveryID)
		record.Status.LeaseUntil = meta.Time{}
		workCtx, cancel := context.WithTimeout(logr.NewContext(ctx, logger), 2*time.Minute)
		err = q.processRecord(workCtx, record)
		cancel()
		if err != nil {
			record.Status.Reason = err.Error()
			errs = append(errs, fmt.Errorf("webhook %s/%s: %w", record.Namespace, record.Name, err))
		}
		// Given up only after an attempt that still left it undecided: a
		// delivery that sat untried past maxPending (channelsd was down while
		// webd kept accepting) gets its real attempt first, and a receiver
		// that asked to hold it longer (HoldUntil) is given that long, since
		// it finishes the delivery itself, visibly, when its own limit passes.
		// The hold is read from the record, where the last attempt that
		// reached a decision stored it, so a failed attempt in between (a
		// provider 502, a delivery error) does not count as the hold ending.
		if pending := q.now().Sub(record.Spec.EnqueuedAt.Time); record.Status.Phase != "done" && pending > maxPending && !q.now().Before(record.Status.HoldUntil.Time) {
			record.Status.Phase = "done"
			record.Status.Reason = fmt.Sprintf("undecided after %s, so finished without starting a session; last reason: %s", pending.Round(time.Minute), record.Status.Reason)
			logger.Info("webhook admission gave up", "pending", pending.Round(time.Second).String(), "reason", record.Status.Reason)
		}
		// Undecided either way — the provider said "not yet", or could not be
		// asked — so the next attempt waits longer than this one did. A "not
		// yet" does NOT reset the count: only a decision ends the backoff,
		// which is what keeps a delivery the provider never settles from being
		// re-admitted, and a token re-minted, on every poll.
		if record.Status.Phase == "done" {
			record.Status.RetryCount = 0
		} else {
			if record.Status.RetryCount < 32 {
				record.Status.RetryCount++
			}
			record.Status.LeaseUntil = meta.NewTime(q.now().Add(retryDelay(record.Status.RetryCount)))
		}
		if previousReason != record.Status.Reason || record.Status.Phase == "done" {
			logger.Info("webhook admission", "phase", record.Status.Phase, "retryCount", record.Status.RetryCount, "reason", record.Status.Reason)
		}
		if updateErr := q.Client.Status().Update(ctx, record); updateErr != nil {
			errs = append(errs, updateErr)
		}
	}
	return errors.Join(errs...)
}
func (q *Queue) claim(ctx context.Context, record *api.WebhookAdmission) (bool, error) {
	if !record.Status.LeaseUntil.IsZero() && q.now().Before(record.Status.LeaseUntil.Time) {
		return false, nil
	}
	record.Status.LeaseUntil = meta.NewTime(q.now().Add(10 * time.Minute))
	if err := q.Client.Status().Update(ctx, record); err != nil {
		if kerrors.IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// processRecord admits one delivery and records the result on it, including
// how long the receiver asked the delivery be held. An attempt that errors
// leaves the stored hold as it was: it learned nothing about the delivery.
func (q *Queue) processRecord(ctx context.Context, record *api.WebhookAdmission) error {
	var ch api.Channel
	if err := q.Client.Get(ctx, client.ObjectKey{Namespace: record.Namespace, Name: record.Spec.ChannelName}, &ch); err != nil {
		if kerrors.IsNotFound(err) {
			record.Status.Phase = "done"
			record.Status.Reason = "channel deleted"
			return nil
		}
		return err
	}
	if ch.UID != record.Spec.ChannelUID {
		record.Status.Phase = "done"
		record.Status.Reason = "channel replaced"
		return nil
	}
	admit := q.Admit
	if admit == nil {
		admit = q.admit
	}
	admission, err := admit(ctx, &ch, record.Spec.Event, record.Spec.Body)
	if err != nil {
		return err
	}
	for _, ready := range admission.Ready {
		if err := q.deliverCohort(ctx, &ch, record, ready); err != nil {
			return err
		}
	}
	record.Status.Reason = admission.Reason
	record.Status.HoldUntil = meta.Time{Time: admission.HoldUntil}
	if admission.Done {
		record.Status.Phase = "done"
	}
	return nil
}
func (q *Queue) admit(ctx context.Context, ch *api.Channel, event string, body []byte) (channelkinds.WebhookAdmission, error) {
	recv, ok := q.receiver(ch)
	if !ok {
		return channelkinds.WebhookAdmission{}, fmt.Errorf("channel kind %q has no webhook receiver", ch.Spec.Kind)
	}
	receiver, ok := recv.(channelkinds.WebhookAdmissionReceiver)
	if !ok || !receiver.RequiresAdmission(ch, event) {
		return channelkinds.WebhookAdmission{Done: true, Reason: "channel no longer defers this event"}, nil
	}
	var secret core.Secret
	if err := q.Client.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: ch.Spec.CredentialsRef.SecretName}, &secret); err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	return receiver.AdmitWebhook(ctx, ch, channelkinds.WebhookSecrets{Data: secret.Data}, event, body, q.ProviderAPIBaseURL)
}
func (q *Queue) deliverCohort(ctx context.Context, ch *api.Channel, record *api.WebhookAdmission, ready channelkinds.AdmittedWebhook) error {
	claim := &api.WebhookAdmission{ObjectMeta: meta.ObjectMeta{Namespace: ch.Namespace, Name: objectName("cohort", string(ch.UID)+"\x00"+ready.ChannelKey), Labels: map[string]string{queueLabel: "cohort"}, OwnerReferences: record.OwnerReferences}, Spec: api.WebhookAdmissionSpec{RecordType: "cohort", ChannelName: ch.Name, ChannelUID: ch.UID, EnqueuedAt: meta.Now()}}
	if err := q.Client.Create(ctx, claim); err != nil {
		if !kerrors.IsAlreadyExists(err) {
			return err
		}
		if err := q.Client.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			return err
		}
	}
	if claim.Status.Phase == "done" {
		return nil
	}
	claimed, err := q.claim(ctx, claim)
	if err != nil {
		return err
	}
	if !claimed {
		return fmt.Errorf("cohort is being admitted by another worker")
	}
	var sessions api.AgentSessionList
	if err := q.Client.List(ctx, &sessions, client.InNamespace(ch.Namespace), client.MatchingLabels{api.LabelChannelName: ch.Name, api.LabelChannelKey: channelkey.LabelValue(ready.ChannelKey)}); err != nil {
		return err
	}
	exists := false
	for _, session := range sessions.Items {
		if session.Annotations[channelUIDAnnotation] == string(ch.UID) {
			exists = true
			break
		}
	}
	if !exists {
		if q.Deliver == nil {
			return fmt.Errorf("deferred webhook delivery is not configured")
		}
		annotations, external := q.triggerProvenance(ch, ready)
		annotations[channelUIDAnnotation] = string(ch.UID)
		err = q.Deliver(ctx, channelkinds.InboundEvent{Channel: ch, ChannelKey: ready.ChannelKey, MessageText: ready.MessageText, AuthzSubject: ch.Spec.AuthzSubject, RawDelivery: record.Spec.Body, DeliveryEvent: record.Spec.Event, TriggerContext: ready.Context, TriggerContextEvent: ready.ContextEvent, External: external, PreTurnAnnotations: annotations})
		if err != nil {
			claim.Status.LeaseUntil = meta.Time{}
			if updateErr := q.Client.Status().Update(ctx, claim); updateErr != nil {
				return errors.Join(err, updateErr)
			}
			return err
		}
	}
	claim.Status.Phase = "done"
	claim.Status.LeaseUntil = meta.Time{}
	return q.Client.Status().Update(ctx, claim)
}

// triggerProvenance derives who an admitted delivery's session is owned by and
// where it came from, the same way the undeferred webhook path does: through
// the receiver's optional trigger-owner and origin-URL capabilities, read off
// the admitted context. Sharing that derivation is what keeps an admitted
// session from naming an owner while leaving out whether the provider vouches
// for them, which readers of that annotation take as "untrusted".
//
// Both are additions to the session and never a gate on it, so a derivation
// failure is logged and the delivery goes ahead without the value. What the
// receiver set itself is kept, except where a derived value has the same key.
func (q *Queue) triggerProvenance(ch *api.Channel, ready channelkinds.AdmittedWebhook) (annotations, external map[string]string) {
	annotations = make(map[string]string, len(ready.PreTurnAnnotations)+3)
	maps.Copy(annotations, ready.PreTurnAnnotations)
	external = maps.Clone(ready.External)
	recv, ok := q.receiver(ch)
	if !ok {
		return annotations, external
	}
	owner, err := channelkinds.TriggerOwnerAnnotations(recv, ch, ready.ContextEvent, ready.Context)
	if err != nil {
		q.Logger.Info("webhook admission: trigger owner derivation failed; session starts without a trigger-owner grant or with the owner untrusted",
			"namespace", ch.Namespace, "channel", ch.Name, "key", ready.ChannelKey, "err", err.Error())
	}
	maps.Copy(annotations, owner)
	if op, ok := recv.(channelkinds.TriggerOriginURLProvider); ok {
		u, has, err := op.TriggerOriginURL(ch, ready.ContextEvent, ready.Context)
		switch {
		case err != nil:
			q.Logger.Info("webhook admission: origin url derivation failed; session input binding will have no origin link",
				"namespace", ch.Namespace, "channel", ch.Name, "key", ready.ChannelKey, "err", err.Error())
		case has:
			if external == nil {
				external = map[string]string{}
			}
			external["origin_url"] = u
		}
	}
	return annotations, external
}

func (q *Queue) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}
