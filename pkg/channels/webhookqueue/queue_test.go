package webhookqueue

import (
	"context"
	"fmt"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkey"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDeferredAdmissionSurvivesRestartAndDeduplicatesCohort(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	ready := false
	delivered := 0
	admit := func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
		if !ready {
			return channelkinds.WebhookAdmission{Reason: "waiting"}, nil
		}
		return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{ChannelKey: "revision-attempt-cohort", MessageText: "ready"}}}, nil
	}
	deliver := func(context.Context, channelkinds.InboundEvent) error { delivered++; return nil }
	now := time.Now()
	clock := func() time.Time { return now }
	q := &Queue{Client: cli, Logger: logr.Discard(), Admit: admit, Deliver: deliver, Now: clock}
	require.NoError(t, q.Process(ctx))
	require.Zero(t, delivered)
	// Another process can pick up durable pending state after restart, once
	// the backoff a "not yet" earned has passed.
	ready = true
	now = now.Add(firstRetryDelay)
	q = &Queue{Client: cli, Logger: logr.Discard(), Admit: admit, Deliver: deliver, Now: clock}
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, delivered)
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":2}`)))
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, delivered)
}

func TestCohortRecoveryDoesNotAdoptPredecessorChannelSession(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "replacement-uid"}}
	old := &api.AgentSession{ObjectMeta: meta.ObjectMeta{Name: "old-session", Namespace: "test", Labels: map[string]string{api.LabelChannelName: ch.Name, api.LabelChannelKey: channelkey.LabelValue("same-cohort")}, Annotations: map[string]string{channelUIDAnnotation: "predecessor-uid"}}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch, old).Build()
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	delivered := 0
	q := &Queue{Client: cli, Logger: logr.Discard(), Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
		return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{ChannelKey: "same-cohort", PreTurnAnnotations: map[string]string{channelUIDAnnotation: "provider-cannot-overwrite"}}}}, nil
	}, Deliver: func(_ context.Context, event channelkinds.InboundEvent) error {
		delivered++
		require.Equal(t, string(ch.UID), event.PreTurnAnnotations[channelUIDAnnotation])
		return nil
	}}
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, delivered)
}

func TestPendingDeliveryRetriesProviderAndDeliveryFailures(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "synthetic-ci", Namespace: "test", UID: "uid1"}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	providerFails, deliveryFails := true, true
	deliveries, providerCalls := 0, 0
	q := &Queue{Client: cli, Logger: logr.Discard(), Now: clock, Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
		providerCalls++
		if providerFails {
			return channelkinds.WebhookAdmission{}, fmt.Errorf("provider unavailable")
		}
		return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{ChannelKey: "cohort"}}}, nil
	}, Deliver: func(context.Context, channelkinds.InboundEvent) error {
		if deliveryFails {
			return fmt.Errorf("session API unavailable")
		}
		deliveries++
		return nil
	}}
	deliveryState := func() api.WebhookAdmissionStatus {
		var records api.WebhookAdmissionList
		require.NoError(t, cli.List(ctx, &records))
		for _, record := range records.Items {
			if record.Spec.RecordType == "delivery" {
				return record.Status
			}
		}
		t.Fatal("delivery record disappeared")
		return api.WebhookAdmissionStatus{}
	}
	require.ErrorContains(t, q.Process(ctx), "provider unavailable")
	state := deliveryState()
	require.EqualValues(t, 1, state.RetryCount)
	require.WithinDuration(t, now.Add(30*time.Second), state.LeaseUntil.Time, time.Second)
	providerFails = false
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, providerCalls, "provider must not be polled before retry-not-before")
	now = now.Add(30 * time.Second)
	require.ErrorContains(t, q.Process(ctx), "session API unavailable")
	state = deliveryState()
	require.EqualValues(t, 2, state.RetryCount)
	require.WithinDuration(t, now.Add(time.Minute), state.LeaseUntil.Time, time.Second)
	deliveryFails = false
	// A new worker recovers after the durable retry window without losing work.
	q = &Queue{Client: cli, Logger: logr.Discard(), Now: clock, Admit: q.Admit, Deliver: q.Deliver}
	now = now.Add(59 * time.Second)
	require.NoError(t, q.Process(ctx))
	require.Zero(t, deliveries)
	now = now.Add(time.Second)
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, deliveries)
	state = deliveryState()
	require.Zero(t, state.RetryCount)
	require.True(t, state.LeaseUntil.IsZero())
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, deliveries)
}

func TestReplacedChannelDeliveryExpiresWithoutProviderCalls(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "synthetic-ci", Namespace: "test", UID: "old-uid"}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	require.NoError(t, cli.Delete(ctx, ch))
	replacement := ch.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.UID = "new-uid"
	require.NoError(t, cli.Create(ctx, replacement))
	q := &Queue{Client: cli, Logger: logr.Discard(), Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
		t.Fatal("replaced delivery must not reach provider")
		return channelkinds.WebhookAdmission{}, nil
	}}
	require.NoError(t, q.Process(ctx))
	var records api.WebhookAdmissionList
	require.NoError(t, cli.List(ctx, &records))
	require.Len(t, records.Items, 1)
	require.Equal(t, "done", records.Items[0].Status.Phase)
	require.Equal(t, "channel replaced", records.Items[0].Status.Reason)
}

func TestStaleConcurrentLeaseCannotWin(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	record := &api.WebhookAdmission{ObjectMeta: meta.ObjectMeta{Name: "claim", Namespace: "test"}, Spec: api.WebhookAdmissionSpec{RecordType: "cohort", ChannelName: "synthetic", ChannelUID: "synthetic-uid", EnqueuedAt: meta.Now()}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(record).Build()
	var first, second api.WebhookAdmission
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(record), &first))
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(record), &second))
	q := &Queue{Client: cli, Logger: logr.Discard()}
	won, err := q.claim(ctx, &first)
	require.NoError(t, err)
	require.True(t, won)
	won, err = q.claim(ctx, &second)
	require.NoError(t, err)
	require.False(t, won)
}

func TestWorkerRestartRecoversExpiredLease(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	now := time.Now().UTC().Truncate(time.Second)
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "synthetic-ci", Namespace: "test", UID: "uid1"}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	var records api.WebhookAdmissionList
	require.NoError(t, cli.List(ctx, &records))
	require.Len(t, records.Items, 1)
	records.Items[0].Status.LeaseUntil = meta.NewTime(now.Add(10 * time.Minute))
	require.NoError(t, cli.Status().Update(ctx, &records.Items[0]))
	delivered := 0
	q := &Queue{Client: cli, Logger: logr.Discard(), Now: func() time.Time { return now }, Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
		return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{ChannelKey: "lease-recovery"}}}, nil
	}, Deliver: func(context.Context, channelkinds.InboundEvent) error { delivered++; return nil }}
	require.NoError(t, q.Process(ctx))
	require.Zero(t, delivered)
	now = now.Add(11 * time.Minute)
	require.NoError(t, q.Process(ctx))
	require.Equal(t, 1, delivered)
}

// provenanceReceiver is a webhook receiver that names a trigger owner, vouches
// for them, and names an origin link, all from the context it is handed.
type provenanceReceiver struct {
	sawEvent string
	sawBody  []byte
	ownerErr error
}

func (*provenanceReceiver) Verify(context.Context, channelkinds.WebhookSecrets, channelkinds.WebhookRequest) error {
	return nil
}

func (*provenanceReceiver) Translate(context.Context, *api.Channel, channelkinds.WebhookRequest) (*channelkinds.WebhookInbound, error) {
	return nil, nil
}

func (r *provenanceReceiver) TriggerOwnerSubject(_ *api.Channel, event string, body []byte) (string, bool, error) {
	r.sawEvent, r.sawBody = event, body
	if r.ownerErr != nil {
		return "", false, r.ownerErr
	}
	return "demo_user:7#user", true, nil
}

func (*provenanceReceiver) TriggerOwnerTrusted(*api.Channel, string, []byte) (bool, error) {
	return true, nil
}

func (*provenanceReceiver) TriggerOriginURL(*api.Channel, string, []byte) (string, bool, error) {
	return "https://forge.example.invalid/demo-org/demo-repo/pull/7", true, nil
}

// An admitted session gets its trigger owner, the provider's vouching for that
// owner, and its origin link through the same receiver capabilities every
// other webhook-started session does, read off the ADMITTED context rather
// than the delivery that happened to complete the set.
func TestAdmittedDeliveryDerivesTriggerOwnerAndOriginFromItsContext(t *testing.T) {
	cases := []struct {
		name     string
		ownerErr error
		check    func(t *testing.T, ev channelkinds.InboundEvent)
	}{
		{
			name: "owner named and vouched for: subject, trusted=true and origin link reach the session",
			check: func(t *testing.T, ev channelkinds.InboundEvent) {
				require.Equal(t, "demo_user:7#user", ev.PreTurnAnnotations[api.AnnotationTriggerOwnerSubject])
				require.Equal(t, api.AnnotationTriggerOwnerTrustedTrue, ev.PreTurnAnnotations[api.AnnotationTriggerOwnerTrusted])
				require.Equal(t, "https://forge.example.invalid/demo-org/demo-repo/pull/7", ev.External["origin_url"])
			},
		},
		{
			name:     "owner derivation fails: delivered anyway, with no owner and no trust claim",
			ownerErr: fmt.Errorf("undecodable context"),
			check: func(t *testing.T, ev channelkinds.InboundEvent) {
				require.NotContains(t, ev.PreTurnAnnotations, api.AnnotationTriggerOwnerSubject)
				require.NotContains(t, ev.PreTurnAnnotations, api.AnnotationTriggerOwnerTrusted)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, core.AddToScheme(scheme))
			ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
			require.NoError(t, Enqueue(ctx, cli, ch, "completion", "", []byte(`{"id":1}`)))

			recv := &provenanceReceiver{ownerErr: tc.ownerErr}
			var delivered []channelkinds.InboundEvent
			q := &Queue{
				Client: cli, Logger: logr.Discard(),
				Receiver: func(*api.Channel) (channelkinds.WebhookReceiver, bool) { return recv, true },
				Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
					return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{
						ChannelKey: "cohort-key", ContextEvent: "change_request", Context: []byte(`{"n":7}`),
						External: map[string]string{"trigger_cohort": "kept"},
					}}}, nil
				},
				Deliver: func(_ context.Context, ev channelkinds.InboundEvent) error {
					delivered = append(delivered, ev)
					return nil
				},
			}
			require.NoError(t, q.Process(ctx))
			require.Len(t, delivered, 1)
			ev := delivered[0]
			require.Equal(t, "change_request", recv.sawEvent, "the owner is derived from the admitted context's event")
			require.Equal(t, []byte(`{"n":7}`), recv.sawBody, "and from the admitted context's body, not the raw delivery")
			require.Equal(t, []byte(`{"id":1}`), ev.RawDelivery, "the signed delivery stays the audit record")
			require.Equal(t, "kept", ev.External["trigger_cohort"], "what the receiver set on the binding is kept")
			require.Equal(t, string(ch.UID), ev.PreTurnAnnotations[channelUIDAnnotation])
			tc.check(t, ev)
		})
	}
}

// A delivery the provider never settles is asked about less and less often,
// and then not at all. Before backoff applied to "not yet", every poll of the
// queue re-admitted it — and admission mints a provider token each time — for
// the whole retention period.
func TestUndecidedDeliveryBacksOffAndStops(t *testing.T) {
	cases := []struct {
		name   string
		answer func() (channelkinds.WebhookAdmission, error)
	}{
		{name: "provider keeps saying not yet: backs off, then finishes undecided",
			answer: func() (channelkinds.WebhookAdmission, error) {
				return channelkinds.WebhookAdmission{Reason: "waiting for .github/workflows/test.yml"}, nil
			}},
		{name: "provider keeps failing: backs off, then finishes undecided",
			answer: func() (channelkinds.WebhookAdmission, error) {
				return channelkinds.WebhookAdmission{}, fmt.Errorf("provider unavailable")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, core.AddToScheme(scheme))
			ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
			require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "delivery-1", []byte(`{"id":1}`)))

			start := time.Now()
			now := start
			var attempts []time.Time
			q := &Queue{Client: cli, Logger: logr.Discard(), Now: func() time.Time { return now },
				Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
					attempts = append(attempts, now)
					return tc.answer()
				},
				Deliver: func(context.Context, channelkinds.InboundEvent) error {
					t.Fatal("an undecided delivery must not start a session")
					return nil
				}}

			// Poll at the production tick for three days: well past the cap,
			// well short of retention.
			const tick = 15 * time.Second
			for now.Before(start.Add(72 * time.Hour)) {
				_ = q.Process(ctx) // the failing case reports its error every attempt; the attempts are the claim
				now = now.Add(tick)
			}

			require.NotEmpty(t, attempts)
			assert.Less(t, len(attempts), 120,
				"a day of attempts at a quarter-hour ceiling is about a hundred; every poll would be %d", int(72*time.Hour/tick))
			for i := 2; i < len(attempts); i++ {
				assert.GreaterOrEqual(t, attempts[i].Sub(attempts[i-1]), attempts[i-1].Sub(attempts[i-2]),
					"attempt %d came sooner after the last than that one did after its predecessor", i)
			}
			assert.GreaterOrEqual(t, attempts[len(attempts)-1].Sub(attempts[len(attempts)-2]), maxRetryDelay)
			assert.LessOrEqual(t, attempts[len(attempts)-1].Sub(start), maxPending+maxRetryDelay+tick,
				"attempts must stop once the delivery has been pending for maxPending")

			var records api.WebhookAdmissionList
			require.NoError(t, cli.List(ctx, &records))
			require.Len(t, records.Items, 1)
			status := records.Items[0].Status
			assert.Equal(t, "done", status.Phase)
			assert.Contains(t, status.Reason, "undecided after", "the record says why it finished")
			assert.Equal(t, "delivery-1", records.Items[0].Spec.DeliveryID)
		})
	}
}

// A "not yet" is a step in the backoff, not a reset of it.
func TestWaitingResultDoesNotResetRetryCount(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(ch).Build()
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	now := time.Now()
	fail := true
	q := &Queue{Client: cli, Logger: logr.Discard(), Now: func() time.Time { return now },
		Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
			if fail {
				return channelkinds.WebhookAdmission{}, fmt.Errorf("provider unavailable")
			}
			return channelkinds.WebhookAdmission{Reason: "waiting"}, nil
		}}
	status := func() api.WebhookAdmissionStatus {
		var records api.WebhookAdmissionList
		require.NoError(t, cli.List(ctx, &records))
		return records.Items[0].Status
	}
	require.Error(t, q.Process(ctx))
	require.EqualValues(t, 1, status().RetryCount)
	fail = false
	now = now.Add(retryDelay(1))
	require.NoError(t, q.Process(ctx))
	st := status()
	assert.EqualValues(t, 2, st.RetryCount)
	assert.WithinDuration(t, now.Add(retryDelay(2)), st.LeaseUntil.Time, time.Second)
}

func queueTestClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	b := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.WebhookAdmission{}).WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	return b.Build()
}

// The worker never holds every record at once: each List asks for one page,
// and records on every page are processed.
func TestProcessPagesTheRecordList(t *testing.T) {
	ctx := context.Background()
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
	var limits []int64
	var continues []string
	funcs := &interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		lo := (&client.ListOptions{}).ApplyOptions(opts)
		records, ok := list.(*api.WebhookAdmissionList)
		if !ok {
			return c.List(ctx, list, opts...)
		}
		limits = append(limits, lo.Limit)
		continues = append(continues, lo.Continue)
		var all api.WebhookAdmissionList
		if err := c.List(ctx, &all); err != nil {
			return err
		}
		require.Len(t, all.Items, 2)
		// Serve one record per page, in name order, as the API server would.
		if all.Items[0].Name > all.Items[1].Name {
			all.Items[0], all.Items[1] = all.Items[1], all.Items[0]
		}
		if lo.Continue == "" {
			records.Items = all.Items[:1]
			records.Continue = "page-2"
			return nil
		}
		records.Items = all.Items[1:]
		return nil
	}}
	cli := queueTestClient(t, funcs, ch)
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":2}`)))
	var admitted []string
	q := &Queue{Client: cli, Logger: logr.Discard(), Admit: func(_ context.Context, _ *api.Channel, _ string, body []byte) (channelkinds.WebhookAdmission, error) {
		admitted = append(admitted, string(body))
		return channelkinds.WebhookAdmission{Done: true, Reason: "nothing to do"}, nil
	}}
	require.NoError(t, q.Process(ctx))
	assert.Equal(t, []int64{listPageSize, listPageSize}, limits, "every List carries a limit")
	assert.Equal(t, []string{"", "page-2"}, continues, "the second page is asked for with the first page's continue token")
	assert.ElementsMatch(t, []string{`{"id":1}`, `{"id":2}`}, admitted, "records on both pages are processed")
}

// A delivery that sat untried for more than maxPending, because channelsd was
// down while webd kept accepting, is tried once before it can be given up.
func TestDeliveryOlderThanMaxPendingIsTriedBeforeGivingUp(t *testing.T) {
	ctx := context.Background()
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
	cli := queueTestClient(t, nil, ch)
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	now := time.Now().Add(maxPending + time.Hour)
	admits, delivered := 0, 0
	q := &Queue{Client: cli, Logger: logr.Discard(), Now: func() time.Time { return now },
		Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
			admits++
			return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{ChannelKey: "cohort", MessageText: "ready"}}}, nil
		},
		Deliver: func(context.Context, channelkinds.InboundEvent) error { delivered++; return nil }}
	require.NoError(t, q.Process(ctx))
	assert.Equal(t, 1, admits, "an untried delivery is admitted, not given up")
	assert.Equal(t, 1, delivered, "and its ready result is delivered")
}

// Redelivering a body whose record already finished is accepted, as before,
// but no longer silently: the log says it will not be admitted again.
func TestRedeliveryOfFinishedRecordIsLogged(t *testing.T) {
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
	cli := queueTestClient(t, nil, ch)
	var lines []string
	ctx := logr.NewContext(context.Background(), funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{}))
	body := []byte(`{"id":1}`)
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "delivery-1", body))
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "delivery-2", body))
	assert.Empty(t, lines, "a redelivery of a record still pending is ordinary")

	q := &Queue{Client: cli, Logger: logr.Discard(), Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
		return channelkinds.WebhookAdmission{Done: true, Reason: "gave up: bad credentials"}, nil
	}}
	require.NoError(t, q.Process(ctx))
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "delivery-3", body))
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "redelivered after its record finished")
	assert.Contains(t, lines[0], `"deliveryID"="delivery-3"`)
	assert.Contains(t, lines[0], `"firstDeliveryID"="delivery-1"`)
	assert.Contains(t, lines[0], "gave up: bad credentials")
	assert.Contains(t, lines[0], `"record"="webhook-delivery-`)
}

// A receiver that asks to hold an undecided delivery longer than maxPending
// (a draft pull request waiting to be marked ready) is given that long; once
// the hold passes, an attempt that is still undecided finishes it.
func TestUndecidedDeliveryIsHeldUntilTheReceiversHoldPasses(t *testing.T) {
	ctx := context.Background()
	ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
	cli := queueTestClient(t, nil, ch)
	require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
	var records api.WebhookAdmissionList
	require.NoError(t, cli.List(ctx, &records))
	start := records.Items[0].Spec.EnqueuedAt.Time
	hold := start.Add(7 * 24 * time.Hour)
	now := start
	q := &Queue{Client: cli, Logger: logr.Discard(), Now: func() time.Time { return now },
		Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
			return channelkinds.WebhookAdmission{Reason: "waiting for ready for review", HoldUntil: hold}, nil
		}}
	phase := func() string {
		var records api.WebhookAdmissionList
		require.NoError(t, cli.List(ctx, &records))
		return records.Items[0].Status.Phase
	}
	for now.Before(hold.Add(-time.Hour)) {
		require.NoError(t, q.Process(ctx))
		now = now.Add(time.Hour)
	}
	assert.NotEqual(t, "done", phase(), "held past maxPending, until the receiver's hold")
	for now.Before(hold.Add(2 * maxRetryDelay)) {
		require.NoError(t, q.Process(ctx))
		now = now.Add(time.Minute)
	}
	assert.Equal(t, "done", phase(), "given up once the hold passed")
}

// A hold outlives one failed attempt. The hold is stored on the record, so a
// draft held for days is not finished by a single provider or delivery error
// once it is older than maxPending; it is delivered when it becomes ready.
func TestHeldDeliverySurvivesOneFailedAttemptPastMaxPending(t *testing.T) {
	cases := []struct {
		name string
		// failAdmit fails the admission; otherwise the delivery of the ready
		// result fails.
		failAdmit bool
	}{
		{name: "admission error after 3 days held: kept, then delivered when ready", failAdmit: true},
		{name: "delivery error as it becomes ready after 3 days held: kept, then delivered", failAdmit: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ch := &api.Channel{ObjectMeta: meta.ObjectMeta{Name: "ci-input", Namespace: "test", UID: "uid1"}}
			cli := queueTestClient(t, nil, ch)
			require.NoError(t, Enqueue(ctx, cli, ch, "workflow_run", "", []byte(`{"id":1}`)))
			var records api.WebhookAdmissionList
			require.NoError(t, cli.List(ctx, &records))
			start := records.Items[0].Spec.EnqueuedAt.Time
			hold := start.Add(7 * 24 * time.Hour)
			now := start
			state := "held"
			delivered := 0
			q := &Queue{Client: cli, Logger: logr.Discard(), Now: func() time.Time { return now },
				Admit: func(context.Context, *api.Channel, string, []byte) (channelkinds.WebhookAdmission, error) {
					switch {
					case state == "failing" && tc.failAdmit:
						return channelkinds.WebhookAdmission{}, fmt.Errorf("provider returned 502")
					case state == "held":
						return channelkinds.WebhookAdmission{Reason: "waiting for ready for review", HoldUntil: hold}, nil
					}
					return channelkinds.WebhookAdmission{Done: true, Ready: []channelkinds.AdmittedWebhook{{ChannelKey: "cohort", MessageText: "ready"}}}, nil
				},
				Deliver: func(context.Context, channelkinds.InboundEvent) error {
					if state == "failing" {
						return fmt.Errorf("session API unavailable")
					}
					delivered++
					return nil
				}}
			status := func() api.WebhookAdmissionStatus {
				var records api.WebhookAdmissionList
				require.NoError(t, cli.List(ctx, &records))
				for _, r := range records.Items {
					if r.Spec.RecordType == "delivery" {
						return r.Status
					}
				}
				t.Fatal("delivery record disappeared")
				return api.WebhookAdmissionStatus{}
			}
			for now.Before(start.Add(3 * 24 * time.Hour)) {
				require.NoError(t, q.Process(ctx))
				now = now.Add(time.Hour)
			}
			require.WithinDuration(t, hold, status().HoldUntil.Time, time.Second, "the hold is stored on the record")

			state = "failing"
			require.Error(t, q.Process(ctx))
			st := status()
			assert.NotEqual(t, "done", st.Phase, "one failed attempt does not end the hold")
			assert.WithinDuration(t, hold, st.HoldUntil.Time, time.Second, "a failed attempt leaves the stored hold alone")

			state = "ready"
			now = st.LeaseUntil.Time
			require.NoError(t, q.Process(ctx))
			assert.Equal(t, 1, delivered, "delivered once it is ready")
			assert.Equal(t, "done", status().Phase)
		})
	}
}
