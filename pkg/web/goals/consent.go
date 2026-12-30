package goals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	domain "github.com/authzed/openagentprimitives/pkg/agent/goals"
	"github.com/authzed/openagentprimitives/pkg/agent/sessionschedule"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/notice"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/goalconsent"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/parkedprompt"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var errConsentDeliveryPending = errors.New("consent notification awaiting durable relay receipt")

type ConsentPublisher struct {
	mu      sync.Mutex
	Service *domain.Service
	Memory  memory.Memory
	Writer  memory.Memory
	Publish channelevents.PublishFunc
}

// Notify is part of the durable goal outbox: publication failures leave the
// event pending. The exact card is signed and saved before it reaches the bus.
func (p *ConsentPublisher) Notify(ctx context.Context, event domain.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Service == nil || p.Service.Store == nil || p.Memory == nil || p.Writer == nil {
		return fmt.Errorf("goal consent collaborators unavailable")
	}
	if event.Action == "execution_decision" {
		g, err := p.Service.Store.Get(ctx, event.Goal.Domain, event.Goal.ID)
		if err != nil {
			return err
		}
		if g.Execution != nil && g.Revision == event.Goal.Revision && g.Execution.Decision != nil && !g.Execution.Decision.Approved {
			// A decline schedules nothing; it is only announced, and only once
			// it is verified. A decision that can never verify (denied, or a
			// malformed witness) is consumed; any other error, such as a
			// publisher key not yet loaded, is returned so the event is retried,
			// as the approve path below does.
			if err := p.Service.ExecutionAuth.VerifyDecision(ctx, g, *g.Execution.Decision); err != nil {
				if permanentVerifyFailure(err) {
					log.FromContext(ctx).Info("declined goal decision did not verify; not announced", "goal", g.ID, "error", err)
					return nil
				}
				log.FromContext(ctx).Info("declined goal decision could not be verified yet; retrying", "goal", g.ID, "error", err)
				return err
			}
			p.noticeDecision(ctx, g, nil)
			return nil
		}
		if g.Execution == nil || g.Revision != event.Goal.Revision || g.Execution.Decision == nil || !g.Execution.Decision.Approved || !time.Now().Before(g.Execution.Terms.ExpiresAt) {
			return nil
		}
		store, ok := p.Service.Store.(domain.OccurrenceStore)
		if !ok {
			return domain.ErrDenied
		}
		if err := p.Service.ExecutionAuth.VerifyDecision(ctx, g, *g.Execution.Decision); err != nil {
			return err
		}
		if g.Domain.GroupOwned() {
			eligible, err := p.validateApprovedGroup(ctx, g)
			if err != nil || !eligible {
				return err
			}
		} else if err := p.Service.ExecutionAuth.Validate(ctx, g, g.Execution.Terms); err != nil {
			if errors.Is(err, domain.ErrDenied) {
				log.FromContext(ctx).Info("approved goal is no longer eligible for scheduling", "goal", g.ID, "error", err)
				return nil
			}
			return err
		}
		if err := p.Service.ExecutionAuth.AuthorizeDispatch(ctx, g); err != nil {
			return err
		}
		if g.Execution.Terms.Event != nil {
			if p.Service.Events == nil {
				return domain.ErrDenied
			}
			if err := p.Service.Events.Activate(ctx, g); err != nil {
				return err
			}
			p.noticeDecision(ctx, g, nil)
			return nil
		}
		first, err := store.Schedule(ctx, g)
		if err != nil {
			return err
		}
		p.noticeDecision(ctx, g, &first.DueAt)
		return nil
	}
	if event.Action != "request_execution" && event.Action != "request_renewal" {
		return nil
	}
	g, err := p.Service.Store.Get(ctx, event.Goal.Domain, event.Goal.ID)
	if err != nil {
		return err
	}
	if event.Action == "request_renewal" {
		// A renewal's card is the goal as the renewal would have it, posted
		// in the run session that hosts it (its Session), and only while it
		// is still the undecided renewal of the approval in force.
		r := g.PendingRenewal
		if r == nil || event.Goal.PendingRenewal == nil || r.Digest != event.Goal.PendingRenewal.Digest || r.Decision != nil || g.Revision != r.RequestRevision+1 {
			return nil
		}
		g = domain.RenewalView(g)
	} else if g.Execution == nil || g.Revision != event.Goal.Revision || g.Execution.Decision != nil {
		return nil
	}
	c := g.Execution
	// A consent requested from a management surface is decided there, in
	// the same click; it is never posted as a card.
	if c.ManagementHosted() {
		return nil
	}
	ns, name, ok := strings.Cut(c.Session, "/")
	if !ok {
		return domain.ErrInvalid
	}
	scope := memory.Scope{Kind: "session", ID: ns + "/" + name}
	ctx = memory.WithCaller(memory.WithSystemApproval(ctx, "system:operator"), "system:operator")
	_, request, err := p.ensureRequest(ctx, g)
	if err != nil {
		return err
	}
	if request.ExpiresAt == nil || !time.Now().Before(*request.ExpiresAt) {
		return nil
	}
	if c.ApprovalMode == "plan" {
		return nil
	}
	var notice func()
	// The operator's renewal card lasts only as long as its run, so a notice
	// says how else to renew. A manager's own renewal is in their own
	// conversation, where they asked.
	if event.Action == "request_renewal" && c.SystemRenewal() {
		notice = func() { p.noticeRenewal(ctx, g, ns, name) }
	}
	return p.publishRetainedRequest(ctx, scope, request, notice)
}

// EnsureRequest is ensureRequest under the publisher's lock, so it never
// races Notify writing the same append-only record.
func (p *ConsentPublisher) EnsureRequest(ctx context.Context, g domain.Goal) (memory.Entry, channelevents.InteractionRequestPayload, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ensureRequest(memory.WithCaller(memory.WithSystemApproval(ctx, "system:operator"), "system:operator"), g)
}

// FindRequest is the operator-signed request record for the consent in
// g.Execution if it is already recorded in the consent's host scope, under
// the publisher's lock; found is false otherwise. Unlike EnsureRequest it
// never writes: a caller that is not the consent's host (a management
// surface deciding a run-hosted renewal) must not re-create a record whose
// host scope may be gone.
func (p *ConsentPublisher) FindRequest(ctx context.Context, g domain.Goal) (memory.Entry, channelevents.InteractionRequestPayload, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx = memory.WithCaller(memory.WithSystemApproval(ctx, "system:operator"), "system:operator")
	entry, found, err := p.findRequest(ctx, g)
	if err != nil || !found {
		return memory.Entry{}, channelevents.InteractionRequestPayload{}, false, err
	}
	request, err := requestOf(entry)
	if err != nil {
		return memory.Entry{}, channelevents.InteractionRequestPayload{}, false, fmt.Errorf("goal %s: decoding consent request %s: %w", g.ID, entry.ID, err)
	}
	return entry, request, true, nil
}

// findRequest reads the request record for the consent in g.Execution from
// its host scope.
func (p *ConsentPublisher) findRequest(ctx context.Context, g domain.Goal) (memory.Entry, bool, error) {
	c := g.Execution
	if c == nil {
		return memory.Entry{}, false, domain.ErrInvalid
	}
	id := "goalconsent-request-" + c.Digest
	entry, found, err := goalconsent.Find(ctx, p.Memory, memory.Scope{Kind: "session", ID: c.Session}, id)
	if err != nil {
		return memory.Entry{}, false, fmt.Errorf("goal %s: reading consent request %s: %w", g.ID, id, err)
	}
	return entry, found, nil
}

// requestOf is the card a request record carries.
func requestOf(entry memory.Entry) (channelevents.InteractionRequestPayload, error) {
	var content goalconsent.Content
	if err := json.Unmarshal(entry.Content, &content); err != nil {
		return channelevents.InteractionRequestPayload{}, err
	}
	var request channelevents.InteractionRequestPayload
	if err := json.Unmarshal(content.Request, &request); err != nil {
		return channelevents.InteractionRequestPayload{}, err
	}
	return request, nil
}

// ensureRequest returns the operator-signed request record for the consent
// in g.Execution (g is the goal as that consent's card shows it: a renewal's
// RenewalView), writing it into the consent's host scope if it is not there
// yet, with the card it carries. Its decision, by a card click or from a
// management surface, is recorded beside it and witnesses it.
func (p *ConsentPublisher) ensureRequest(ctx context.Context, g domain.Goal) (memory.Entry, channelevents.InteractionRequestPayload, error) {
	entry, found, err := p.findRequest(ctx, g)
	if err != nil {
		return memory.Entry{}, channelevents.InteractionRequestPayload{}, err
	}
	if !found {
		entry, err = consentEntry(g, time.Now().UTC())
		if err != nil {
			return memory.Entry{}, channelevents.InteractionRequestPayload{}, err
		}
		entry, err = p.Writer.Put(ctx, entry)
		if err != nil {
			return memory.Entry{}, channelevents.InteractionRequestPayload{}, fmt.Errorf("goal %s: recording consent request %s: %w", g.ID, "goalconsent-request-"+g.Execution.Digest, err)
		}
	}
	request, err := requestOf(entry)
	if err != nil {
		return memory.Entry{}, channelevents.InteractionRequestPayload{}, err
	}
	return entry, request, nil
}

// noticeRenewal posts, beside a renewal card, a plain notice in the run that
// hosts it (g is the renewal view): the card lasts only as long as that run,
// so the notice says when the approval runs out and how else to renew it.
// It is best-effort: a failure is logged, and the card is unaffected.
func (p *ConsentPublisher) noticeRenewal(ctx context.Context, g domain.Goal, ns, name string) {
	if g.PriorExecution == nil {
		return
	}
	title := []rune(strings.Join(strings.Fields(g.Title), " "))
	if len(title) > 200 {
		title = append(title[:199], '…')
	}
	n := notice.New(categories.GoalApprovalExpiring, notice.Args{
		Lead:     fmt.Sprintf("%s: approval expires %s.", string(title), g.PriorExecution.Terms.ExpiresAt.UTC().Format("2 Jan 2006, 15:04 UTC")),
		NextStep: "A manager can renew it from the agent's home view, where available, or by asking me to renew it.",
		Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceParticipants},
	})
	if err := n.Publish(p.Publish, channelevents.SessionRef{Namespace: ns, Name: name}, "goalrenewal-notice-"+g.Execution.Digest); err != nil {
		log.FromContext(ctx).Info("group goal renewal notice could not be posted; the renewal card was", "goal", g.ID, "session", ns+"/"+name, "error", err)
	}
}

// permanentVerifyFailure reports whether a VerifyDecision error says the
// decision will never verify, rather than that it could not be checked now.
func permanentVerifyFailure(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.Is(err, domain.ErrDenied) || errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
}

// noticeDecision announces a decided execution request in the conversation it
// was asked in: who decided and, for an approval, when the first run is (nil
// for one started by an event), or for an approved renewal, when the next run
// is. A consent decided on a management surface is
// shown there in the same click and is not announced. Best-effort, like
// noticeRenewal: a failure is logged and the decision stands.
func (p *ConsentPublisher) noticeDecision(ctx context.Context, g domain.Goal, firstRun *time.Time) {
	c := g.Execution
	if c == nil || c.Decision == nil || c.ManagementHosted() {
		return
	}
	ns, name, ok := strings.Cut(c.Session, "/")
	if !ok {
		log.FromContext(ctx).Info("goal decision not announced: the requesting conversation is not a session", "goal", g.ID, "session", c.Session)
		return
	}
	title := []rune(strings.Join(strings.Fields(g.Title), " "))
	if len(title) > 200 {
		title = append(title[:199], '…')
	}
	email := identity.DecodeForDisplay(c.Decision.Owner)
	decider := channelevents.ExternalIdentity{Kind: "email", ExternalID: identity.RawExternalID(email), Email: identity.Email(email)}
	args := notice.Args{Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceParticipants}}
	if c.Decision.Approved {
		// A renewal continues a series that has already run, so its next
		// occurrence is not a first run.
		lead, by, run := "Approved: ", "Approved by", "First run"
		if c.Renews != "" {
			lead, by, run = "Renewed: ", "Renewed by", "Next run"
		}
		args.Lead = lead + string(title)
		args.Fields = []channelevents.InteractionField{{Label: by, Value: email, Mentions: []channelevents.ExternalIdentity{decider}}}
		if firstRun != nil {
			// The first window was fixed when the approval was asked for; one
			// decided late (or a renewal, whose window 0 may already have
			// run) names the next window still ahead, or no time at all.
			if next, ok := p.nextRunAfter(ctx, g, *firstRun); ok {
				args.Fields = append(args.Fields, channelevents.InteractionField{Label: run, Value: next.UTC().Format("Mon 2 Jan 2006, 15:04 UTC")})
			}
		} else {
			args.Fields = append(args.Fields, channelevents.InteractionField{Label: "Runs", Value: "When the event it watches for happens"})
		}
		if s := c.Terms.Schedule; s != nil {
			if desc, err := sessionschedule.Describe(*s); err == nil {
				args.Fields = append(args.Fields, channelevents.InteractionField{Label: "Schedule", Value: fmt.Sprintf("%s, up to %d runs", desc, s.MaxRuns)})
			} else {
				log.FromContext(ctx).Info("goal decision notice: schedule not describable; leaving out the Schedule line", "goal", g.ID, "error", err.Error())
			}
		}
	} else {
		args.Lead = "Declined: " + string(title)
		args.Fields = []channelevents.InteractionField{{Label: "Declined by", Value: email, Mentions: []channelevents.ExternalIdentity{decider}}}
		args.NextStep = "It will not run. Ask me to request it again with different terms."
	}
	n := notice.New(categories.GoalExecutionDecided, args)
	if err := n.Publish(p.Publish, channelevents.SessionRef{Namespace: ns, Name: name}, "goaldecision-notice-"+c.Digest); err != nil {
		log.FromContext(ctx).Info("goal decision could not be announced; the decision stands", "goal", g.ID, "session", c.Session, "approved", c.Decision.Approved, "error", err)
	}
}

// nextRunAfter is firstRun when it is still ahead, else the first of the
// approval's windows that is (the same choice the management view makes for
// its next run). ok is false when none is left or the windows cannot be
// resolved; the latter is logged.
func (p *ConsentPublisher) nextRunAfter(ctx context.Context, g domain.Goal, firstRun time.Time) (time.Time, bool) {
	now := time.Now()
	if p.Service != nil && p.Service.Now != nil {
		now = p.Service.Now()
	}
	if firstRun.After(now) {
		return firstRun, true
	}
	windows, err := g.Execution.Terms.ExecutionWindows()
	if err != nil {
		log.FromContext(ctx).Info("goal decision notice: approved runs not resolvable; leaving out the run time", "goal", g.ID, "error", err.Error())
		return time.Time{}, false
	}
	for _, w := range windows {
		if w.DueAt.After(now) {
			return w.DueAt, true
		}
	}
	return time.Time{}, false
}

// validateApprovedGroup re-runs the group rules for an approved group goal,
// with the approving manager (Decision.Owner) as the decider.
//
//	(true, nil)   eligible: schedule it.
//	(false, nil)  definitively ineligible (definitiveGroupRefusal): logged,
//	              and the event is consumed — retrying cannot help, and a
//	              fresh approval is a new event.
//	(false, err)  anything else — a lookup that failed, membership not yet
//	              synced, no group validator: logged and returned, so the
//	              outbox keeps the event and retries it.
func (p *ConsentPublisher) validateApprovedGroup(ctx context.Context, g domain.Goal) (bool, error) {
	v, ok := p.Service.ExecutionAuth.(domain.GroupExecutionValidator)
	if !ok {
		err := fmt.Errorf("group goal execution is not served by this authority")
		log.FromContext(ctx).Info("approved group goal could not be checked for scheduling; will retry", "goal", g.ID, "digest", g.Execution.Digest, "error", err)
		return false, err
	}
	err := v.ValidateGroupExecution(ctx, g, g.Execution.Terms, g.Execution.Decision.Owner)
	if err == nil {
		return true, nil
	}
	if definitiveGroupRefusal(err) {
		log.FromContext(ctx).Info("approved group goal is no longer eligible for scheduling; it needs a fresh approval", "goal", g.ID, "digest", g.Execution.Digest, "error", err)
		return false, nil
	}
	log.FromContext(ctx).Info("approved group goal could not be checked for scheduling; will retry", "goal", g.ID, "digest", g.Execution.Digest, "error", err)
	return false, err
}

// publishRetainedRequest keeps the outbox pending until the relay records the
// exact request. A successful bus publish alone can lose a card during restart.
//
// afterPublish, when set, runs once the card itself has been handed to the
// bus (not on a replay that finds it already retained).
func (p *ConsentPublisher) publishRetainedRequest(ctx context.Context, scope memory.Scope, request channelevents.InteractionRequestPayload, afterPublish func()) error {
	retained := func() (bool, error) {
		record, found, err := parkedprompt.Find(ctx, p.Memory, scope, request.RequestRef)
		if err != nil || !found {
			return false, err
		}
		var envelope channelevents.Envelope
		if err := json.Unmarshal(record.Envelope, &envelope); err != nil {
			return false, err
		}
		var recorded channelevents.InteractionRequestPayload
		if err := json.Unmarshal(envelope.Payload, &recorded); err != nil {
			return false, err
		}
		want, err := json.Marshal(request)
		if err != nil {
			return false, err
		}
		actual, err := json.Marshal(recorded)
		if err != nil {
			return false, err
		}
		if record.Category != request.Category || string(actual) != string(want) {
			return false, fmt.Errorf("%w: retained consent request mismatch", domain.ErrConflict)
		}
		return true, nil
	}
	if found, err := retained(); err != nil || found {
		return err
	}
	ns, name, ok := strings.Cut(scope.ID, "/")
	if !ok || p.Publish == nil {
		return domain.ErrDenied
	}
	if err := channelevents.PublishOut(p.Publish, ns, name, channelevents.KindInteractionRequest, request); err != nil {
		return err
	}
	if afterPublish != nil {
		afterPublish()
	}
	if found, err := retained(); err != nil || found {
		return err
	}
	return errConsentDeliveryPending
}

// Request returns only the exact platform-signed card for this live session's
// request. The plan presenter cannot rewrite its authority or destination.
func (p *ConsentPublisher) Request(ctx context.Context, g domain.Goal) (*channelevents.InteractionRequestPayload, error) {
	if g.Execution == nil || g.Execution.ApprovalMode != "plan" || g.Execution.Decision != nil {
		return nil, domain.ErrConflict
	}
	ctx = memory.WithCaller(memory.WithSystemApproval(ctx, "system:operator"), "system:operator")
	entry, found, err := goalconsent.Find(ctx, p.Memory, memory.Scope{Kind: "session", ID: g.Execution.Session}, "goalconsent-request-"+g.Execution.Digest)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, domain.ErrNotFound
	}
	var content goalconsent.Content
	if err := json.Unmarshal(entry.Content, &content); err != nil {
		return nil, err
	}
	var request channelevents.InteractionRequestPayload
	if err := json.Unmarshal(content.Request, &request); err != nil {
		return nil, err
	}
	if request.ExpiresAt == nil {
		return nil, domain.ErrConflict
	}
	if !time.Now().Before(*request.ExpiresAt) {
		current, err := p.Service.Store.Get(ctx, g.Domain, g.ID)
		if err != nil {
			return nil, err
		}
		if current.Execution == nil || current.Execution.Digest != g.Execution.Digest || current.Execution.Decision == nil || !current.Execution.Decision.Approved {
			return nil, domain.ErrConflict
		}
	}
	return &request, nil
}

// consentEntry builds the exact reviewed card before committing execution intent.
// The retained record is copied into a signed decision witness. Bounding its
// encoded size leaves room for that copy and provenance under the ingress cap.
func consentEntry(g domain.Goal, now time.Time) (memory.Entry, error) {
	c := g.Execution
	if c == nil {
		return memory.Entry{}, domain.ErrInvalid
	}
	ns, name, ok := strings.Cut(c.Session, "/")
	if !ok {
		return memory.Entry{}, domain.ErrInvalid
	}
	scope := memory.Scope{Kind: "session", ID: c.Session}
	id := "goalconsent-request-" + c.Digest
	if g.Domain.GroupOwned() {
		request, err := groupConsentRequest(g, ns, name, id, now)
		if err != nil {
			return memory.Entry{}, err
		}
		return consentRecord(g, scope, id, request, now)
	}
	owner := identity.CanonicalFromTrusted(g.Domain.Owner, "verified goal domain owner")
	email := identity.DecodeForDisplay(owner.String())
	audience := channelevents.ExternalIdentity{Kind: "email", ExternalID: identity.RawExternalID(email), Email: identity.Email(email)}
	// The canonical addressee must round-trip; non-email channel identities
	// need their durable directory mapping before this path can support them.
	canonical, e := identity.FromExternal(identity.Kind(audience.Kind), "", "", identity.Email(email)).Canonical()
	if e != nil || canonical != owner {
		return memory.Entry{}, domain.ErrDenied
	}
	details, e := json.Marshal(cardGoal(g))
	if e != nil {
		return memory.Entry{}, e
	}
	expiry := cardExpiry(c, now)
	evidence := evidenceLines(c.Terms)
	b := c.Terms.Bounds
	request := channelevents.InteractionRequestPayload{AgentSessionRef: channelevents.SessionRef{Namespace: ns, Name: name}, Category: categories.GoalExecutionConsent, RequestRef: id,
		Lead: "Allow one private reminder?", Body: "Runs once at the time below. You’ll approve a fresh plan before it sends the report or reminder.",
		Fields: []channelevents.InteractionField{
			{Label: "Run once", Value: c.Terms.DueAt.UTC().Format("2 Jan 2006, 15:04:05 UTC")},
			{Label: "Authorization ends", Value: c.Terms.ExpiresAt.UTC().Format("2 Jan 2006, 15:04:05 UTC")},
			{Label: "Limits", Value: fmt.Sprintf("%d seconds · %d turns · %d tokens", b.DurationSeconds, b.Turns, b.Tokens)},
			{Label: "Permitted action", Value: "Send a private report or reminder (respond_to_user)"},
			{Label: "Private recipient", Value: email, Mentions: []channelevents.ExternalIdentity{audience}},
			{Label: "Agent", Value: g.Domain.Class},
			{Label: "Plan approval timeout", Value: fmt.Sprintf("%d seconds", b.ApprovalSeconds)},
		},
		Excerpt: &channelevents.InteractionExcerpt{Label: fmt.Sprintf("Goal · revision %d", g.Revision), Content: fmt.Sprintf("%s\n\nOutcome: %s\n\nRequired evidence:\n%s", g.Title, g.Outcome, strings.Join(evidence, "\n"))},
		Details: details, Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceRequester, Requester: &audience}, ExpiresAt: &expiry,
		Actions: []channelevents.InteractionAction{{ID: "approve", Label: "Authorize", Kind: channelevents.ActionKindDecision}, {ID: "deny", Label: "Decline", Kind: channelevents.ActionKindDecision}}}
	if schedule := c.Terms.Schedule; schedule != nil {
		description, err := sessionschedule.Describe(*schedule)
		if err != nil {
			return memory.Entry{}, err
		}
		windows, err := c.Terms.ExecutionWindows()
		if err != nil {
			return memory.Entry{}, err
		}
		loc, err := time.LoadLocation(schedule.Timezone)
		if err != nil {
			return memory.Entry{}, err
		}
		request.Lead = "Allow scheduled private reminders?"
		request.Body = "Each session needs a fresh plan approval before sending. Quiet hours defer reminders; missed run windows are skipped."
		request.Fields[0] = channelevents.InteractionField{Label: "Schedule", Value: fmt.Sprintf("%s at %s · %s · up to %d runs", description, c.Terms.DueAt.In(loc).Format("15:04:05"), schedule.Timezone, schedule.MaxRuns)}
		request.Fields = append(request.Fields, channelevents.InteractionField{Label: "First run", Value: windows[0].DueAt.In(loc).Format("2 Jan 2006, 15:04:05 MST")},
			channelevents.InteractionField{Label: "Run window", Value: fmt.Sprintf("%s; ends sooner at quiet hours or authorization expiry", (time.Duration(schedule.RunWindowSeconds) * time.Second).String())},
			channelevents.InteractionField{Label: "Series limits", Value: fmt.Sprintf("%d planned sessions · at most %d turns and %d tokens total", len(windows), int64(len(windows))*b.Turns, int64(len(windows))*b.Tokens)})
		request.Fields[2].Label = "Limits per session"
		if len(schedule.QuietHours) > 0 {
			request.Fields = append(request.Fields, channelevents.InteractionField{Label: "Quiet hours", Value: sessionschedule.QuietDescription(*schedule)})
		}
	}
	if event := c.Terms.Event; event != nil {
		request.Lead = "Monitor this goal for changes?"
		request.Body = "Matching events create a private session. Each session needs a fresh plan approval. Quiet hours defer work within its original deadline; events arriving while a launch is pending are skipped."
		// The subject can come from an observation rather than the owner, so it
		// is shown quoted, as data.
		request.Fields[0] = channelevents.InteractionField{Label: "Watch", Value: fmt.Sprintf("%s · %s · up to %d sessions", event.Predicate.Kind, strconv.Quote(event.Predicate.Subject), event.MaxRuns)}
		request.Fields[2].Label = "Limits per session"
		request.Fields = append(request.Fields, channelevents.InteractionField{Label: "Source", Value: event.Source.ID}, channelevents.InteractionField{Label: "Event deadline", Value: fmt.Sprintf("%s after observation; authorization expiry may end it sooner", time.Duration(event.RunWindowSeconds)*time.Second)}, channelevents.InteractionField{Label: "Quiet hours", Value: sessionschedule.QuietDescription(sessionschedule.Spec{Timezone: event.Timezone, QuietHours: event.QuietHours})})
	}
	if c.Terms.ActionApproval == "standing_private" {
		request.Body = "Authorize private delivery without another approval for each run. Each fresh plan must stay within this watch or schedule, recipient, and limits. Quiet hours defer reminders; missed windows are skipped. You can pause or cancel the goal."
		request.Fields = append(request.Fields, channelevents.InteractionField{Label: "Action approval", Value: "Unattended private delivery only. A plan that asks for any other action is refused."})
	}
	if report := c.Terms.Report; report != nil {
		request.Lead = "Allow this private observation collector?"
		request.Body = "Runs within the schedule and limits above. Reports are private agent observations; they do not independently verify external facts. You can pause or cancel this goal."
		if c.Terms.ActionApproval == "standing_private" {
			request.Body += " Publish within this scope without another approval for each run."
		} else {
			request.Body += " Each run asks you to approve a fresh plan before publishing."
		}
		actions := []string{"Publish a private observation for " + report.Subject}
		for _, op := range c.Terms.AllowedOperations {
			if op == "respond_to_user" {
				actions = append(actions, "Send a private report to you")
			}
		}
		request.Fields[3].Value = strings.Join(actions, "; ")
		request.Fields = append(request.Fields, channelevents.InteractionField{Label: "Observation", Value: report.Kind + " · " + report.Subject})
		if c.Terms.ActionApproval == "standing_private" {
			request.Fields[len(request.Fields)-2].Value = "Unattended private reporting within these terms. A plan that asks for any other action is refused."
		}
	}
	return consentRecord(g, scope, id, request, now)
}

// consentRecord is the retained request record: the goal as reviewed and the
// exact card, bounded so its later copy into a decision witness fits.
func consentRecord(g domain.Goal, scope memory.Scope, id string, request channelevents.InteractionRequestPayload, now time.Time) (memory.Entry, error) {
	raw, e := json.Marshal(request)
	if e != nil {
		return memory.Entry{}, e
	}
	content, e := json.Marshal(goalconsent.Content{Goal: cardGoal(g), Request: raw})
	if e != nil {
		return memory.Entry{}, e
	}
	entry := memory.Entry{Scope: scope, ID: id, Kind: goalconsent.KindName, CreatedAt: now.UTC().Truncate(time.Microsecond), Content: content}
	if err := checkConsentSize(entry.Content); err != nil {
		return memory.Entry{}, err
	}
	return entry, nil
}

// cardExpiry is when the card lapses unanswered: the approval timeout, but
// never after the authorization itself ends.
func cardExpiry(c *domain.ExecutionConsent, now time.Time) time.Time {
	expiry := now.UTC().Add(time.Duration(c.Terms.Bounds.ApprovalSeconds) * time.Second)
	if expiry.After(c.Terms.ExpiresAt) {
		expiry = c.Terms.ExpiresAt
	}
	return expiry
}

// renewalCardExpiry is when a renewal card lapses unanswered: when the
// approval it renews runs out, or when the run hosting it can last no longer,
// whichever is first — not the per-run plan approval timeout, which would
// give managers seconds to renew. The run may end sooner still; the card is
// best-effort, and the notice beside it says how else to renew.
//
// A manager's own renewal (not SystemRenewal) is posted in their own
// conversation, which outlives a run: it lasts until the approval runs out.
func renewalCardExpiry(c, renewed *domain.ExecutionConsent, now time.Time) time.Time {
	expiry := renewed.Terms.ExpiresAt.UTC()
	if c.SystemRenewal() {
		expiry = now.UTC().Add(time.Duration(c.Terms.Bounds.DurationSeconds) * time.Second)
	}
	if expiry.After(renewed.Terms.ExpiresAt) {
		expiry = renewed.Terms.ExpiresAt.UTC()
	}
	return expiry
}

// cardGoal is g as a consent card and its signed record carry it: the goal
// and the consent asked for, without the other consents it holds (what a
// renewal replaces, the last approved terms), which the decision never reads
// and which would crowd the record past its size bound.
func cardGoal(g domain.Goal) domain.Goal {
	g.PriorExecution, g.LastApprovedTerms, g.PendingRenewal, g.BlockedReason = nil, nil, nil, ""
	return g
}

func evidenceLines(t domain.ExecutionTerms) []string {
	evidence := make([]string, 0, len(t.Evidence))
	for _, item := range t.Evidence {
		evidence = append(evidence, fmt.Sprintf("• %s", item))
	}
	return evidence
}

// groupConsentRequest is a group goal's consent card. It is posted in the
// conversation the goal was requested from (the requesting session's own
// route), for everyone there to see; who may decide is not the audience but
// the card's one resource — manage on this goal, checked at click time — so
// any current manager can approve and nobody else can. No email-canonical
// owner is needed: a group has none.
//
// Trusted fields are computed from the terms: schedule, bounds, destination
// and the standing plan's What, rendered by the plan gate's own card builder.
// Everything the model wrote (title, outcome, evidence, the plan's Why) goes in
// the inert excerpt.
func groupConsentRequest(g domain.Goal, ns, name, id string, now time.Time) (channelevents.InteractionRequestPayload, error) {
	c := g.Execution
	t := c.Terms
	if t.Group == nil {
		return channelevents.InteractionRequestPayload{}, fmt.Errorf("%w: a group goal's consent needs its group destination", domain.ErrInvalid)
	}
	details, err := json.Marshal(cardGoal(g))
	if err != nil {
		return channelevents.InteractionRequestPayload{}, err
	}
	expiry := cardExpiry(c, now)
	if c.IsRenewal() && g.PriorExecution != nil {
		expiry = renewalCardExpiry(c, g.PriorExecution, now)
	}
	b := t.Bounds
	when := channelevents.InteractionField{Label: "Run once", Value: t.DueAt.UTC().Format("2 Jan 2006, 15:04:05 UTC")}
	if schedule := t.Schedule; schedule != nil {
		description, err := sessionschedule.Describe(*schedule)
		if err != nil {
			return channelevents.InteractionRequestPayload{}, err
		}
		loc, err := time.LoadLocation(schedule.Timezone)
		if err != nil {
			return channelevents.InteractionRequestPayload{}, err
		}
		when = channelevents.InteractionField{Label: "Schedule", Value: fmt.Sprintf("%s at %s · %s · up to %d runs", description, t.DueAt.In(loc).Format("15:04:05"), schedule.Timezone, schedule.MaxRuns)}
	}
	identityLine := "The agent's own identity"
	if t.AgentIdentity != "" {
		identityLine = "The agent's identity " + strconv.Quote(t.AgentIdentity)
	}
	fields := []channelevents.InteractionField{
		when,
		{Label: "Authorization ends", Value: t.ExpiresAt.UTC().Format("2 Jan 2006, 15:04:05 UTC")},
		{Label: "Limits per run", Value: fmt.Sprintf("%d seconds · %d turns · %d tokens", b.DurationSeconds, b.Turns, b.Tokens)},
		{Label: "Posts to", Value: t.Group.Channel + " (this conversation)"},
		// "Agent" is read back as the agent's display name; keep it bare.
		{Label: "Agent", Value: g.Domain.Class},
		{Label: "Acts as", Value: identityLine},
		{Label: "Who can approve", Value: fmt.Sprintf("Any manager of this goal (%d listed)", len(g.Managers))},
		{Label: "Plan approval timeout", Value: fmt.Sprintf("%d seconds", b.ApprovalSeconds)},
	}
	body := "Runs act as the agent and post here. Each run asks a manager of this goal to approve a fresh plan before it acts. Any manager can pause or cancel it."
	var rationale string
	if t.StandingPlan != nil {
		plan := plangate.BuildCard(plangate.CardInput{Plan: *t.StandingPlan, WholePlan: true})
		fields = append(fields, channelevents.InteractionField{Label: "Standing plan", Value: plan.What})
		rationale = plan.Why
		if t.ActionApproval == "standing_plan" {
			body = "Runs act as the agent and post here. A run whose plan stays within the standing plan below needs no further approval; anything beyond it asks a manager of this goal. Any manager can pause or cancel it."
		}
	}
	excerpt := fmt.Sprintf("%s\n\nOutcome: %s\n\nRequired evidence:\n%s", g.Title, g.Outcome, strings.Join(evidenceLines(t), "\n"))
	if rationale != "" {
		excerpt += "\n\nThe agent's reasons for the plan:\n" + rationale
	}
	lead := "Approve this group goal's standing plan?"
	if c.IsRenewal() {
		// The operator asks, not a person: say what it continues.
		lead = "Renew this group goal's approval?"
		body = "Approving continues the current approval on the same terms from the time below; until then the current approval stays in force, and if nobody approves, the goal stops when it runs out. " + body
	}
	typ, goalID, perm := g.ManageRef()
	return channelevents.InteractionRequestPayload{AgentSessionRef: channelevents.SessionRef{Namespace: ns, Name: name}, Category: categories.GoalGroupExecutionConsent, RequestRef: id,
		Lead: lead, Body: body, Fields: fields,
		Excerpt:   &channelevents.InteractionExcerpt{Label: fmt.Sprintf("Goal · revision %d", g.Revision), Content: excerpt},
		Details:   details,
		Resources: []channelevents.InteractionResourceRef{{Type: typ, ID: goalID, Permission: perm}},
		Audience:  channelevents.InteractionAudience{Scope: channelevents.AudienceParticipants},
		ExpiresAt: &expiry,
		Actions:   []channelevents.InteractionAction{{ID: "approve", Label: "Approve", Kind: channelevents.ActionKindDecision}, {ID: "deny", Label: "Decline", Kind: channelevents.ActionKindDecision}}}, nil
}

const maxConsentContentBytes = 30000

func checkConsentSize(content []byte) error {
	if len(content) > maxConsentContentBytes {
		return fmt.Errorf("%w: consent evidence too large to approve; shorten the outcome or evidence", domain.ErrInvalid)
	}
	return nil
}

// CheckExecutionConsent prevents an oversized card from stranding an execution
// request after its revision and audit intent have already been committed.
func (s *Server) CheckExecutionConsent(_ context.Context, g domain.Goal) error {
	_, err := consentEntry(g, time.Now().UTC())
	return err
}
