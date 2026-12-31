// Package outage waits out an API server that cannot complete a write, as
// opposed to one that has answered it.
//
// The case it exists for is an operator restart. The admission webhooks that
// gate a session runner's own writes are failurePolicy: Fail and are served BY
// THE OPERATOR, which runs replicas: 1 with strategy: Recreate (its memory PVC
// is ReadWriteOnce). Every `oap install`, image bump, eviction and drain
// therefore refuses those writes for a while, although each is valid and will
// be admitted the moment the webhook is back.
package outage

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Schedule is how long, and how patiently, a write waits out an outage before
// giving up. See Default for the sizing argument.
type Schedule struct {
	Initial time.Duration
	Cap     time.Duration
	Budget  time.Duration
}

// Default is sized to outlive an operator restart: two minutes covers a
// teardown + schedule + image-pull + boot window with room. The cap keeps a
// long outage from becoming one sparse poll; the jitter Wait adds keeps every
// runner in the cluster from retrying in lockstep.
//
// The budget is finite because a runner blocked forever on a write shows no
// progress and nothing times it out.
var Default = Schedule{
	Initial: time.Second,
	Cap:     15 * time.Second,
	Budget:  2 * time.Minute,
}

// Is reports whether err is the API server saying it could not COMPLETE the
// request for a server-side reason the caller can outlive.
//
// Classified by HTTP status, not by k8s reason string: an undialable
// failurePolicy: Fail webhook comes back as 500 ("Internal error occurred:
// failed calling webhook …"), and that status's reason field is not dependable
// across API-server versions.
//
// A webhook DENIAL (403 Forbidden) is deliberately excluded: it is a verdict, so
// retrying would spin for the whole budget on a write that will never be
// admitted and blunt the gate into a slow failure.
func Is(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status().Code {
	case http.StatusInternalServerError,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusRequestTimeout,
		http.StatusTooManyRequests:
		return true
	}
	return false
}

// Waiter spends one write's outage budget. It is not safe for concurrent use.
type Waiter struct {
	schedule Schedule
	log      *slog.Logger
	delay    time.Duration
	waited   time.Duration
}

// NewWaiter returns a Waiter for one write. logArgs identify the write in
// every line it logs. Both boundaries of a wait are logged at INFO
// (no-silent-errors), so a paused session and its recovery are visible in
// runner logs rather than inferred.
func (s Schedule) NewWaiter(logArgs ...any) *Waiter {
	return &Waiter{schedule: s, log: slog.Default().With(logArgs...), delay: s.Initial}
}

// Wait sleeps one capped, jittered, exponentially growing step after err, and
// reports whether to try the write again. False means the budget is spent or
// ctx ended, and the caller should return err: the write's own error names the
// real cause.
func (w *Waiter) Wait(ctx context.Context, err error) bool {
	// This check is also what terminates a retry loop: it guarantees
	// waited < Budget below, so the clamp yields a strictly positive d and
	// waited grows by at least that much every pass. Weaken it and the clamp
	// goes non-positive and the loop spins.
	if w.waited >= w.schedule.Budget {
		w.log.Info("giving up on an API write after waiting out the server-outage budget",
			"waited", w.waited.String(), "err", err.Error())
		return false
	}
	d := min(wait.Jitter(w.delay, 0.2), w.schedule.Budget-w.waited)
	if !w.Waited() {
		w.log.Info("API write refused because the server could not complete it (admission webhook unreachable during an operator restart?); waiting it out",
			"budget", w.schedule.Budget.String(), "err", err.Error())
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		w.log.Info("context cancelled while waiting out a server outage; surfacing the original write error",
			"err", err.Error())
		return false
	case <-timer.C:
	}
	w.waited += d
	w.delay = min(w.delay*2, w.schedule.Cap)
	return true
}

// Waited reports whether this write has waited at all.
func (w *Waiter) Waited() bool { return w.waited > 0 }

// Admitted records that the write went through, logging the recovery if it had
// to wait.
func (w *Waiter) Admitted() {
	if w.Waited() {
		w.log.Info("API write admitted after waiting out a server outage", "waited", w.waited.String())
	}
}

// Create creates obj, waiting out a server outage. Any other refusal is
// returned at once.
//
// obj's name must be unique to this call. A 5xx does not say whether the
// create landed, so AlreadyExists on a RETRY is read as the earlier attempt
// having succeeded; on the first attempt it is returned like any refusal.
func (s Schedule) Create(ctx context.Context, c client.Client, obj client.Object) error {
	w := s.NewWaiter("write", "create", "namespace", obj.GetNamespace(), "name", obj.GetName())
	for {
		err := c.Create(ctx, obj)
		switch {
		case err == nil, w.Waited() && apierrors.IsAlreadyExists(err):
			w.Admitted()
			return nil
		case !Is(err) || !w.Wait(ctx, err):
			return err
		}
	}
}
