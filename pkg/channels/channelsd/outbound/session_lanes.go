package outbound

import (
	"context"
	"slices"
	"sync"

	"github.com/nats-io/nats.go"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
)

// DefaultMaxConcurrentSessions bounds how many sessions' envelopes the relay
// works on at once when Relay.MaxConcurrentSessions is unset. Bounded rather
// than one-per-session because every lane ends in a channel kind's API (Slack's
// is rate-limited per workspace), and a burst of sessions should queue here, in
// order, rather than as a burst of 429s.
const DefaultMaxConcurrentSessions = 16

// laneBacklogWarnEvery is how often (in queued envelopes) a single session's
// backlog is logged as it grows — and, once the lane is full, how often its
// dropped progress is (see noteDropLocked). A lane only backs up when its own deliveries are slow, so this is
// the signal that names the session doing it.
const laneBacklogWarnEvery = 500

// DefaultMaxLaneBacklog caps one session's queued envelopes when
// Relay.MaxLaneBacklog is unset. A lane whose deliveries are wedged keeps
// receiving whatever its runner publishes; without a cap that is unbounded
// process memory. What happens past the cap depends on what the envelope is —
// see backlogClass.
const DefaultMaxLaneBacklog = 10000

// backlogClass is how a full lane treats one envelope. The classes exist
// because "drop the newest" is blind to what the newest is: a lane fills with
// per-token progress, and the envelope that arrives last is the reply.
type backlogClass int

const (
	// backlogOrdinary is dropped on arrival at a full lane, unless a
	// backlogSheddable envelope is queued to give up its place instead.
	backlogOrdinary backlogClass = iota
	// backlogSheddable is progress that a later envelope supersedes. A full
	// lane evicts it from the queue, oldest first, to admit any arrival —
	// newer progress included, since the newest snapshot is the one worth
	// keeping. It is dropped on arrival only when nothing sheddable is queued
	// to give up its place.
	backlogSheddable
	// backlogProtected is something a person is waiting on. It is never
	// dropped to keep a lane within its cap: with nothing sheddable left to
	// evict it is admitted anyway, into a reserve the size of the cap again.
	// Only past that — a lane holding two caps' worth, at least one of them
	// entirely made of envelopes that are not progress — is it dropped, which
	// is what keeps the memory bound a bound.
	backlogProtected
)

// sessionLanes runs the relay's handler concurrently ACROSS sessions and
// strictly in arrival order WITHIN one.
//
// nats.go dispatches a subscription's callbacks on a single goroutine, and the
// relay subscribes to every session's outbound tree with one subscription, so
// handling inline put every session in one line: a slow delivery for one
// session — a rate-limited API call, a slow upload — held up every other
// session's replies and approval prompts behind it. The NATS callback now only
// enqueues; each session with work queued has one goroutine draining its own
// lane, so its envelopes still reach the channel in the order the runner
// published them (stream deltas before the reply that finalises them, a card
// before its resolution).
//
// A lane's goroutine exits as soon as its queue is empty, so idle sessions cost
// nothing. The queue is capped (see DefaultMaxLaneBacklog), and a full lane
// drops rather than blocks. Blocking is not backpressure here: the
// subscription is core NATS, with no acknowledgement and no redelivery, so a
// blocked callback only moves the queue into the client library — where it
// holds every session's envelopes, not one's, and overflows by dropping
// whatever arrives next for any of them. Dropping here at least chooses what
// is lost (see backlogClass) and says so: every drop is logged, and each
// overflow episode is reported once through onOverflow.
type sessionLanes struct {
	handle     func(*nats.Msg)
	slots      chan struct{} // counting semaphore over concurrently-running handlers
	maxBacklog int
	ctx        context.Context

	// classify says how a full lane treats msg; nil treats every envelope as
	// backlogOrdinary. Set before the first dispatch.
	classify func(msg *nats.Msg) backlogClass
	// onOverflow is called on the lane's own goroutine, holding a slot like
	// any delivery, once per overflow episode: after the first envelope of
	// the episode is dropped, and not again until the lane has drained to
	// half its cap. nil reports nothing beyond the log. Set before the first
	// dispatch.
	onOverflow func(key string)

	mu    sync.Mutex
	lanes map[string]*lane
	idle  *sync.Cond // signalled whenever a lane is retired; used by wait
}

type lane struct {
	pending   []queuedMsg
	sheddable int // how many of pending are backlogSheddable

	// The current overflow episode: how many envelopes it has dropped, and
	// whether its report is still owed or already made.
	dropped     int
	reportOwed  bool
	reportedYet bool
}

type queuedMsg struct {
	msg   *nats.Msg
	class backlogClass
}

func newSessionLanes(ctx context.Context, maxConcurrent, maxBacklog int, handle func(*nats.Msg)) *sessionLanes {
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultMaxConcurrentSessions
	}
	if maxBacklog <= 0 {
		maxBacklog = DefaultMaxLaneBacklog
	}
	l := &sessionLanes{
		handle:     handle,
		slots:      make(chan struct{}, maxConcurrent),
		maxBacklog: maxBacklog,
		ctx:        ctx,
		lanes:      map[string]*lane{},
	}
	l.idle = sync.NewCond(&l.mu)
	return l
}

// dispatch enqueues msg on its session's lane, starting the lane's drainer if
// it is not already running. Never blocks on handler work.
func (l *sessionLanes) dispatch(key string, msg *nats.Msg) {
	class := backlogOrdinary
	if l.classify != nil {
		class = l.classify(msg)
	}
	l.mu.Lock()
	ln, running := l.lanes[key]
	if !running {
		ln = &lane{}
		l.lanes[key] = ln
	}
	before := len(ln.pending)
	if before >= l.maxBacklog && !l.makeRoomLocked(key, ln, msg, class) {
		l.mu.Unlock()
		return
	}
	ln.pending = append(ln.pending, queuedMsg{msg: msg, class: class})
	if class == backlogSheddable {
		ln.sheddable++
	}
	// Only when the queue actually grew. An arrival admitted by evicting
	// queued progress leaves it the same length, at the cap — a multiple of
	// laneBacklogWarnEvery by default — and logging it here would be a line
	// per token for the whole overflow; noteDropLocked already logs the
	// eviction, throttled.
	if n := len(ln.pending); n > before && n%laneBacklogWarnEvery == 0 {
		log.FromContext(l.ctx).Info("outbound relay: session backlog growing; its deliveries are slower than its output",
			"lane", key, "queued", n)
	}
	l.mu.Unlock()
	if !running {
		go l.drain(key, ln)
	}
}

// makeRoomLocked decides what a full lane gives up for msg, and reports
// whether msg is to be queued. Caller holds l.mu.
func (l *sessionLanes) makeRoomLocked(key string, ln *lane, msg *nats.Msg, class backlogClass) bool {
	switch {
	case ln.sheddable > 0:
		// Queued progress gives up its place, to newer progress as much as
		// to anything else. Oldest first: it is the most stale, and the
		// furthest from the envelope that supersedes it.
		i := slices.IndexFunc(ln.pending, func(q queuedMsg) bool { return q.class == backlogSheddable })
		evicted := ln.pending[i]
		ln.pending = slices.Delete(ln.pending, i, i+1)
		ln.sheddable--
		l.noteDropLocked(key, ln, evicted, "dropped a queued progress update to make room")
		return true
	case class == backlogProtected && len(ln.pending) < 2*l.maxBacklog:
		return true
	default:
		l.noteDropLocked(key, ln, queuedMsg{msg: msg, class: class}, "dropped on arrival")
		return false
	}
}

// noteDropLocked records one dropped envelope against the lane's overflow
// episode. Caller holds l.mu.
//
// Progress is logged on the episode's first drop and every
// laneBacklogWarnEvery after — it arrives per token, and a line each would
// bury the one that matters. A protected envelope is logged every time: each
// is a reply or a prompt somebody will not receive.
func (l *sessionLanes) noteDropLocked(key string, ln *lane, q queuedMsg, how string) {
	ln.dropped++
	ln.reportOwed = !ln.reportedYet
	if q.class != backlogProtected && ln.dropped != 1 && ln.dropped%laneBacklogWarnEvery != 0 {
		return
	}
	_, _, kind, _ := channelevents.ParseOutSubjectKind(q.msg.Subject)
	log.FromContext(l.ctx).Info("outbound relay: session backlog full; "+how,
		"session", key, "kind", string(kind), "subject", q.msg.Subject,
		"waitedOnByAPerson", q.class == backlogProtected,
		"queued", len(ln.pending), "droppedThisEpisode", ln.dropped)
}

func (l *sessionLanes) drain(key string, ln *lane) {
	for {
		l.mu.Lock()
		if ln.reportOwed {
			// Ahead of the queue, so the session hears about the loss before
			// more of what survived it, and once: reportedYet holds further
			// reports off until the episode ends below.
			ln.reportOwed, ln.reportedYet = false, true
			l.mu.Unlock()
			if l.onOverflow != nil {
				l.slots <- struct{}{}
				l.onOverflow(key)
				<-l.slots
			}
			continue
		}
		if len(ln.pending) == 0 {
			delete(l.lanes, key)
			l.idle.Broadcast()
			l.mu.Unlock()
			return
		}
		next := ln.pending[0]
		ln.pending[0] = queuedMsg{}
		ln.pending = ln.pending[1:]
		if next.class == backlogSheddable {
			ln.sheddable--
		}
		if ln.reportedYet && len(ln.pending) <= l.maxBacklog/2 {
			// The episode is over once the lane has visibly recovered, not
			// the moment it dips under the cap — a lane hovering at the cap
			// would otherwise report on every envelope.
			log.FromContext(l.ctx).Info("outbound relay: session backlog recovered",
				"session", key, "queued", len(ln.pending), "droppedThisEpisode", ln.dropped)
			ln.reportedYet, ln.dropped = false, 0
		}
		l.mu.Unlock()

		// A slot per ENVELOPE, not per lane: a session with a long backlog
		// yields between envelopes, so it cannot hold a slot while others wait.
		l.slots <- struct{}{}
		l.handle(next.msg)
		<-l.slots
	}
}

// wait blocks until every lane has drained.
func (l *sessionLanes) wait() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.lanes) > 0 {
		l.idle.Wait()
	}
}

// waitCtx is wait bounded by ctx, for shutdown: it returns ctx's error if the
// lanes are still busy when ctx ends. The waiter it leaves behind in that case
// exits when the lanes finally drain.
func (l *sessionLanes) waitCtx(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		l.wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
