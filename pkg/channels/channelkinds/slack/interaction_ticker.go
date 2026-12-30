// pkg/channels/channelkinds/slack/interaction_ticker.go
//
// The public-post expiry ticker for the Interaction renderer: a background
// goroutine that periodically edits an interaction's public note with the
// publisher's original body plus an elapsed caption ("_Nm elapsed._"), so an
// observer watching the channel sees that the request is still open, what it is
// about, and how long it has been waiting. Cadence and formatting come from
// awaitingTickInterval / awaitingMaxDuration / formatElapsedSuffix
// (sender_helpers.go).
//
// Every tick re-sends the note's buttons with it, since an edit replaces the
// whole message and the note is where an approver in the conversation acts
// from.
//
// Lifecycle: launched from sendRequest ONLY when p.ExpiresAt != nil &&
// p.Audience.PublicNote (tool_approval is the one note-posting category that
// expires today), against the public note's deliveryRef; cancelled when the interaction_applied edit for
// the same RequestRef arrives (sendApplied → stopExpiryTicker). Best-effort
// and in-process like the delivery store — a channelsd restart loses the
// ticker, and the note simply stops updating.
package slack

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"
	slackapi "github.com/slack-go/slack"
)

// tickerHandle wraps a running ticker's cancel func so the launching goroutine
// can identity-compare (pointer equality — context.CancelFunc values are not
// comparable) when self-cleaning its own map entry, without clobbering a newer
// ticker that happens to share the same RequestRef.
type tickerHandle struct {
	cancel context.CancelFunc
	// done is closed when the ticker's goroutine has returned, so a caller
	// that must be sure no further tick can land (stopExpiryTicker) can wait
	// for it rather than merely ask it to stop.
	done chan struct{}
	// uncertain is set, before done is closed, when the ticker's last edit
	// gave up waiting for Slack: whether Slack applied it is then unknown.
	uncertain bool
}

// tickUpdateTimeout bounds one tick's chat.update. The update runs on its
// own context, which stopping the ticker does NOT cancel: cancelling the
// request would only stop us waiting, not take the edit back from Slack, and
// it could then land after the edit the stopper is about to make. So a tick
// in flight is always let finish, within this bound.
const tickUpdateTimeout = 3 * time.Second

// tickerStopTimeout bounds how long stopExpiryTicker waits for a ticker to
// return. Above tickUpdateTimeout, so it is only ever reached by an update
// that ignores its own deadline; it exists so nothing can hold up the
// delivery that is waiting indefinitely.
const tickerStopTimeout = 5 * time.Second

// launchExpiryTicker starts the public-post expiry ticker for requestRef in a
// background goroutine (its own context, derived from context.Background() so it
// outlives the request-handling ctx — the legacy driver did the same). The
// handle is stored under tickMu so stopExpiryTicker (the applied path, and the
// supersede path) can stop it and wait for it. Callers gate on ref.TS != "" && requestRef != ""; this method
// re-checks defensively so a mis-gated call is a safe no-op rather than a leaked
// goroutine. If a ticker somehow already exists for requestRef it is cancelled
// first, so the map never leaks a superseded goroutine. body is the publisher's
// PublicNoteBody (the same text already posted as the initial public note); the
// ticker re-renders it on every tick with the elapsed suffix appended, instead
// of a content-free generic caption — see runInteractionTicker.
//
// actions are the buttons the note was posted with. Every tick re-renders the
// whole message, so they are re-sent with it: a tick that dropped them would
// take the Approve/Review buttons off a pending request a few seconds after
// it was posted.
func (s *interactionSender) launchExpiryTicker(ref deliveryRef, requestRef string, startedAt time.Time, body string, logger logr.Logger, actions ...slackapi.BlockElement) {
	if ref.TS == "" || requestRef == "" {
		return
	}
	tickCtx, cancel := context.WithCancel(context.Background())
	h := &tickerHandle{cancel: cancel, done: make(chan struct{})}

	s.tickMu.Lock()
	if s.tickCancel == nil {
		s.tickCancel = map[string]*tickerHandle{}
	}
	prev, hadPrev := s.tickCancel[requestRef]
	s.tickCancel[requestRef] = h
	s.tickMu.Unlock()
	if hadPrev {
		// Supersede any existing ticker for this ref — never leak it. Called
		// outside the lock: don't hold tickMu across cancel(), which may block
		// on the ticker goroutine's own tickMu acquisition in its self-cleanup.
		prev.cancel()
	}

	go func() {
		// Closed last, after the map entry is gone: whoever waits on it then
		// knows both that no tick is running and that none will start.
		defer close(h.done)
		h.uncertain = s.runInteractionTicker(tickCtx, ref, startedAt, awaitingTickInterval, body, logger, actions...)
		// Self-cleanup: the ticker returned on its own (max duration / edit
		// error / ctx cancel). Drop our entry so the map stays bounded, but only
		// if it is still ours — a concurrent launchExpiryTicker for the same
		// RequestRef may have superseded us and installed a newer handle we must
		// not delete. cancel() is idempotent, so stopExpiryTicker racing us is
		// safe either way.
		s.tickMu.Lock()
		if s.tickCancel[requestRef] == h {
			delete(s.tickCancel, requestRef)
		}
		s.tickMu.Unlock()
		cancel()
	}()
}

// stopExpiryTicker stops and forgets the public-post expiry ticker for
// requestRef, for a caller about to edit the note it re-renders. It stops the
// ticker from starting another tick and then WAITS for it to return, so no
// tick can land after the caller's own edit. A tick already in flight is let
// finish (its update has its own bounded context; see tickUpdateTimeout) —
// cancelling that request would stop us waiting for it, not stop Slack
// applying it.
//
// It reports whether the note is known to be free of the ticker: true when
// none was running, or it returned with its last edit known to have
// completed; false (logged) when that last edit gave up waiting for Slack, or
// the ticker had not returned within tickerStopTimeout. A missing key (never
// launched, already stopped) is a no-op that reports true. The wait holds no
// lock: the goroutine's own cleanup takes tickMu, so waiting under it would
// deadlock.
func (s *interactionSender) stopExpiryTicker(requestRef string, logger logr.Logger) bool {
	s.tickMu.Lock()
	h, ok := s.tickCancel[requestRef]
	if ok {
		delete(s.tickCancel, requestRef)
	}
	s.tickMu.Unlock()
	if !ok {
		return true
	}
	h.cancel()
	select {
	case <-h.done:
		if h.uncertain {
			logger.Info("interaction expiry ticker's last edit timed out; whether Slack applied it is unknown",
				"requestRef", requestRef)
			return false
		}
		return true
	case <-time.After(tickerStopTimeout):
		logger.Info("interaction expiry ticker did not stop in time; its note may be re-rendered once more",
			"requestRef", requestRef, "waited", tickerStopTimeout.String())
		return false
	}
}

// runInteractionTicker periodically edits the public note at ref with its
// original body plus an elapsed caption. It reproduces the legacy
// runPendingTicker loop exactly:
// time.NewTicker(interval); on each tick, stop if elapsed exceeds
// awaitingMaxDuration, else chat.update the note; stop on ctx cancel (the
// applied path stops it via stopExpiryTicker) or on an update error.
// Cancellation is observed only BETWEEN ticks: an update already started
// finishes on its own bounded context, and the return value says whether it
// gave up waiting for Slack (true: whether it was applied is unknown). Every
// termination path returns (defer ticker.Stop() releases the timer), so the
// goroutine never leaks and the update loop never runs away — the three exits
// are ctx-cancel, max-duration, and update-error, all logged, never swallowed.
//
// interval is a parameter (production passes awaitingTickInterval; tests pass a
// fast interval) so a test can drive many ticks without touching the
// package-level constant — the same test seam toolApprovalPending.Interval used.
// body is the publisher's PublicNoteBody — what is being asked — which the
// tick re-renders with the elapsed suffix appended rather than discarding. An
// empty body is defensive: sendRequest always threads a non-empty value when
// it posted a note, and the note still reads correctly on its fixed lead
// alone.
func (s *interactionSender) runInteractionTicker(ctx context.Context, ref deliveryRef, startedAt time.Time, interval time.Duration, body string, logger logr.Logger, actions ...slackapi.BlockElement) bool {
	if interval <= 0 {
		return false
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	refLabel := ref.ChannelID + ":" + ref.TS
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			// A select with both cases ready picks either, so a tick can be
			// chosen after cancellation. Cancelled means stopped: do not
			// start another edit.
			if ctx.Err() != nil {
				return false
			}
			elapsed := time.Since(startedAt)
			if elapsed > awaitingMaxDuration {
				logger.Info("interaction expiry ticker hit max duration; stopping",
					"ref", refLabel, "elapsed", elapsed.String())
				return false
			}
			// Re-render in the same shape the note was posted in. A tick that
			// rewrote it as a plain section would silently downgrade a live
			// message every few seconds.
			ticked := strings.TrimSpace(body + " " + formatElapsedSuffix(elapsed))
			// Not ctx: see tickUpdateTimeout.
			updateCtx, cancelUpdate := context.WithTimeout(context.WithoutCancel(ctx), tickUpdateTimeout)
			_, _, _, err := s.client.UpdateMessageContext(updateCtx, ref.ChannelID, ref.TS,
				slackapi.MsgOptionText(publicNoteNotifyText(ticked), false),
				slackapi.MsgOptionBlocks(publicNoteBlocks(ticked, actions...)...),
			)
			timedOut := updateCtx.Err() != nil
			cancelUpdate()
			if err != nil {
				logger.Info("interaction expiry ticker: chat.update failed; stopping",
					"ref", refLabel, "timedOut", timedOut, "err", err.Error())
				return timedOut
			}
		}
	}
}
