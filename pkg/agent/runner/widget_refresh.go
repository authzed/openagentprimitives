package runner

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// widgetSaveInterval is the least time from the end of one save of a widget to
// the start of the next. A save costs a render, a stored page, a status write
// and a message to every viewer, and anyone who may interact with the session
// can cause one, so the cost must not follow how fast they click. Five seconds
// holds a script to at most 12 a minute, while a person changing a selector
// twice in a row waits a few seconds for the second page. The first is never
// delayed.
const widgetSaveInterval = 5 * time.Second

// widgetSaves decides which refreshed pages are saved, and when. Pages with one
// widgetKey replace each other, so for each key only the newest page waiting is
// kept, and one goroutine at a time saves it.
//
// Newest means requested last, not returned last: if a viewer picks "us" and
// then "eu", a slow answer for "us" must not undo the later choice. Each call
// takes a number from ticket before it runs, and the highest number wins.
type widgetSaves struct {
	mu   sync.Mutex
	last uint64
	keys map[string]*widgetSaveState
}

type widgetSaveState struct {
	running  bool        // a goroutine is saving this key's pages
	saving   *widgetPage // being saved now
	waiting  *widgetPage // newest page not yet started
	shown    uint64      // ticket of the page viewers were last given
	lastSave time.Time   // when the last save ended; zero before the first
}

type widgetPage struct {
	ticket uint64
	origin string
	res    *tool.UIResourceSpec
}

// ticket returns the next request number.
func (s *widgetSaves) ticket() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	return s.last
}

// state returns key's entry, creating it. The caller holds mu.
func (s *widgetSaves) state(key string) *widgetSaveState {
	st := s.keys[key]
	if st == nil {
		st = &widgetSaveState{}
		if s.keys == nil {
			s.keys = map[string]*widgetSaveState{}
		}
		s.keys[key] = st
	}
	return st
}

// offer makes page the one to save next and returns the page that gives way: the
// one it replaces, or page itself when a later request is already waiting or
// shown. start is true when the caller must start the goroutine.
func (s *widgetSaves) offer(key string, page *widgetPage) (dropped *widgetPage, start bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(key)
	if page.ticket < st.shown || (st.waiting != nil && page.ticket < st.waiting.ticket) {
		return page, false
	}
	dropped, st.waiting = st.waiting, page
	start = !st.running
	st.running = true
	return dropped, start
}

// wait returns how long until key's waiting page may be saved. ok is false when
// none is waiting, and the goroutine must then end.
func (s *widgetSaves) wait(key string) (d time.Duration, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(key)
	if st.waiting == nil {
		st.running = false
		if st.lastSave.IsZero() && st.shown == 0 {
			delete(s.keys, key)
		}
		return 0, false
	}
	if st.lastSave.IsZero() {
		return 0, true
	}
	return time.Until(st.lastSave.Add(widgetSaveInterval)), true
}

// take moves key's waiting page, if any, to saving and returns it. stale is true
// when viewers have since been given a later one.
func (s *widgetSaves) take(key string) (page *widgetPage, stale bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(key)
	st.saving, st.waiting = st.waiting, nil
	return st.saving, st.saving != nil && st.saving.ticket < st.shown
}

// done records that the page taken is finished with. attempted is false when
// nothing was rendered, which the interval then does not count.
func (s *widgetSaves) done(key string, attempted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(key)
	st.saving = nil
	if attempted {
		st.lastSave = time.Now()
	}
}

// claim reports whether the page numbered ticket may be shown under key. It may
// not once a later request's page is shown. When it may, record must be called
// once viewers have been given it, and not if saving it failed: until then an
// earlier request's page may still take the widget's place. The caller holds
// uiResourceDeps.Mu across both, so no other page can be shown in between.
func (s *widgetSaves) claim(key string, ticket uint64) (record func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ticket < s.state(key).shown {
		return nil, false
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		st := s.state(key)
		st.shown = max(st.shown, ticket)
	}, true
}

// abandon forgets and returns every page not yet saved.
func (s *widgetSaves) abandon() []*widgetPage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*widgetPage
	for _, st := range s.keys {
		for _, p := range []*widgetPage{st.saving, st.waiting} {
			if p != nil {
				out = append(out, p)
			}
		}
		st.saving, st.waiting = nil, nil
	}
	return out
}

// saveWidgetRefresh handles a ui:// page returned by an app tool: a widget's
// refresh button. The new page is saved and takes the widget's place for
// everyone viewing the session, through the same path as a widget the agent
// showed. Without this it would be dropped, and only a later agent run could
// update what other viewers see.
//
// It updates and never adds. The page must carry the key of a widget this
// session already shows, so a viewer's clicks cannot fill the session with
// widgets or push another one out. Keys cover the server's origin, so it can
// only be the calling server's own widget.
//
// The save runs in the background: the caller already has its answer, and
// rendering can take longer than a browser waits. It may also start late, or be
// skipped for a later page; see widgetSaves. ticket is the call's number from
// widgetSaves.ticket. ctx must be the session's, as it ends the goroutine.
func (l *Loop) saveWidgetRefresh(ctx context.Context, origin string, ticket uint64, widget *tool.UIResourceSpec) {
	logger := ctrllog.FromContext(ctx).WithValues("session", l.SessionKey.Namespace+"/"+l.SessionKey.Name, "origin", origin)
	key := widgetKey(ctx, widget)
	if key == "" || widget.Origin != origin || l.Client == nil {
		logger.Info("app tool returned a page that does not replace a widget; not saved", "uri", widget.URI)
		return
	}
	dropped, start := l.widgetSaves.offer(key, &widgetPage{ticket: ticket, origin: origin, res: widget})
	if dropped != nil {
		logger.Info("a refreshed widget gave way to one requested later; not saved", "uri", dropped.res.URI)
	}
	if start {
		go l.runWidgetSaves(ctx, key)
	}
}

// runWidgetSaves saves key's pages until none is waiting or ctx ends.
func (l *Loop) runWidgetSaves(ctx context.Context, key string) {
	for {
		d, ok := l.widgetSaves.wait(key)
		if !ok {
			return
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		page, stale := l.widgetSaves.take(key)
		attempted := false
		switch {
		case page == nil:
		case ctx.Err() != nil:
			l.logUnsavedWidget(ctx, page)
		case stale:
			ctrllog.FromContext(ctx).Info("a refreshed widget gave way to one the agent showed later; not saved",
				"session", l.SessionKey.Namespace+"/"+l.SessionKey.Name, "origin", page.origin, "uri", page.res.URI)
		default:
			attempted = l.saveWidgetPage(ctx, key, page)
		}
		l.widgetSaves.done(key, attempted)
	}
}

// saveWidgetPage saves one page and reports whether it got as far as rendering.
func (l *Loop) saveWidgetPage(ctx context.Context, key string, page *widgetPage) (attempted bool) {
	logger := ctrllog.FromContext(ctx).WithValues("session", l.SessionKey.Namespace+"/"+l.SessionKey.Name, "origin", page.origin)
	defer func() {
		if r := recover(); r != nil {
			logger.Info("saving a refreshed widget panicked", "err", fmt.Sprint(r))
		}
	}()
	var sess spiceboxv1alpha1.AgentSession
	if err := l.Client.Get(ctx, k8sclient.ObjectKey{Namespace: l.SessionKey.Namespace, Name: l.SessionKey.Name}, &sess); err != nil {
		logger.Info("saving a refreshed widget: reading the session failed", "uri", page.res.URI, "err", err.Error())
		return false
	}
	if !slices.ContainsFunc(sess.Status.ActiveWidgets, func(w spiceboxv1alpha1.WidgetRef) bool { return w.Key == key }) {
		logger.Info("app tool returned a page for a widget this session does not show; not saved", "uri", page.res.URI)
		return false
	}
	deps := l.uiDeps()
	deps.Claim = func(key string) (func(), bool) { return l.widgetSaves.claim(key, page.ticket) }
	// Already escalated: whoever clicked is looking at the page, so no
	// "open the session view" message is posted to the channel.
	escalated := true
	attempted = true
	applyUIResource(ctx, deps, l.EchoPublish, l.EnvelopeSigner, l.SessionKey.Namespace, l.SessionKey.Name,
		l.sessionUID(), &escalated, tool.Result{UIResource: page.res})
	return attempted
}

// LogUnsavedWidgets logs each refreshed page that has not been saved. The
// runner's main calls it on the way out: a run that ends normally exits before
// the saving goroutines would see the context end.
func (l *Loop) LogUnsavedWidgets(ctx context.Context) {
	for _, p := range l.widgetSaves.abandon() {
		l.logUnsavedWidget(ctx, p)
	}
}

func (l *Loop) logUnsavedWidget(ctx context.Context, p *widgetPage) {
	ctrllog.FromContext(ctx).Info("the runner stopped before a refreshed widget was saved; viewers keep the earlier page",
		"session", l.SessionKey.Namespace+"/"+l.SessionKey.Name, "origin", p.origin, "uri", p.res.URI)
}
