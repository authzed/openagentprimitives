package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/parkedprompt"
)

// HandleInteractionRequest is the category-generic inbound park handler. The
// runner's approval gates publish interaction_request(<category>) on the IN
// subject; this writes and dedups a self-contained PendingInteractions entry via
// WriteOwned and re-emits the request on OUT for the generic renderer.
//
// It writes no PHASE-deriving status condition — phase=AwaitingDecision derives
// from the runner's signed lifecycle projection (DecisionAsked), independent of
// this list. It DOES restore the parallel OBSERVABLE condition the removed typed
// approval-request handlers always wrote, registry-driven: when the parked
// category declares a Category.PendingCondition, that condition is set True here.
// This is not a phase authority — it is the channelsd-owned surface the in-process
// e2e factory (which never reaches the operator's phase projection) reads, and the
// observability signal an operator greps CR status for.
//
// Category-agnostic write-list + re-emit-OUT: there is no per-category branch —
// the registered Category + the payload fields drive everything.
//
// The AgentSession it parks against is env.Session, which is the authorized
// session only because internal/cmd/channelsd/main.go's envelopeHandler cross-checked it
// against the NATS subject and dropped any mismatch before dispatching here.
// Same for HandleInteractionApplied below, which clears an entry by the same key.
func (p *Pipeline) HandleInteractionRequest(ctx context.Context, env channelevents.Envelope) error {
	if env.Kind != channelevents.KindInteractionRequest {
		return fmt.Errorf("HandleInteractionRequest: unexpected kind %q", env.Kind)
	}
	var pl channelevents.InteractionRequestPayload
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		return fmt.Errorf("decode interaction request payload (session %s/%s): %w",
			env.Session.Namespace, env.Session.Name, err)
	}
	if err := pl.Validate(); err != nil {
		return fmt.Errorf("interaction request (session %s/%s, requestRef %q): %w",
			env.Session.Namespace, env.Session.Name, pl.RequestRef, err)
	}
	cat, ok := channelinteractions.Get(pl.Category)
	if !ok {
		return fmt.Errorf("interaction request: unknown category %q (session %s/%s, requestRef %q)",
			pl.Category, env.Session.Namespace, env.Session.Name, pl.RequestRef)
	}

	// A request already past its deadline is neither parked nor re-emitted. Its
	// producer has stopped waiting, so a pending entry would mark the session as
	// awaiting a decision nobody can make, and the outbound relay would drop the
	// re-emitted card anyway (promptExpiredInTransit). This covers the IN leg
	// lagging, and a runner re-publishing outstanding requests after a restart.
	// An entry an earlier, still-live copy of this request already parked is not
	// cleared here; that is the producer's timeout report's job.
	if pl.ExpiredAt(p.nowOrWallClock()) {
		log.FromContext(ctx).Info("interaction request: expired before channelsd received it; not parking or delivering",
			"session", env.Session.Namespace+"/"+env.Session.Name, "category", pl.Category,
			"requestRef", pl.RequestRef, "expiresAt", pl.ExpiresAt.UTC().Format(time.RFC3339))
		return nil
	}

	// Only parking categories get a durable entry; a non-parking category
	// (link/notice card) is delivered but never tracked. Still re-emit OUT so
	// the renderer runs.
	if cat.Park != "" {
		key := client.ObjectKey{Namespace: env.Session.Namespace, Name: env.Session.Name}
		requestedAt := metav1.NewTime(p.Now())
		// The entry is appended to the queue AS IT IS NOW, and the write is locked
		// on that read (updateApprovalStatus): a park or a clear of another request
		// landing in between redoes this one from a fresh read rather than being
		// overwritten by it. A park that gave up would leave the runner waiting on
		// a prompt nobody was shown, so it is redone, not abandoned.
		parkCtx := log.IntoContext(ctx, log.FromContext(ctx).WithValues("requestRef", pl.RequestRef))
		if _, err := updateApprovalStatus(parkCtx, p.K8s, key, func(sess *spiceboxv1alpha1.AgentSession) error {
			// Dedup: the runner re-publishes outstanding requests on restart; the
			// resume path must not duplicate the entry. A matched entry is never
			// appended a second time — nothing changes, so nothing is written —
			// and the request is still re-emitted on OUT (idempotent render) below.
			for _, existing := range sess.Status.PendingInteractions {
				if existing.RequestID == pl.RequestRef {
					return nil
				}
			}
			sess.Status.PendingInteractions = append(sess.Status.PendingInteractions, spiceboxv1alpha1.PendingInteraction{
				RequestID:        pl.RequestRef,
				Category:         pl.Category,
				ApproverSubject:  approverSubjectFor(cat, pl, env.Session.Namespace, env.Session.Name),
				RequestRef:       pl.RequestRef,
				RequestedAt:      requestedAt,
				AgentDisplayName: agentDisplayNameFromFields(pl),
				Summary:          pl.Lead,
			})
			// Restore the category's observable pending condition (registry-driven, no
			// per-category branch). This is a parallel surface — NOT a phase input.
			if cat.PendingCondition != "" {
				_, n := pendingConditionActive(sess.Status.PendingInteractions, cat.PendingCondition)
				conditions.Set(sess, &sess.Status.Conditions, metav1.Condition{
					Type:    cat.PendingCondition,
					Status:  metav1.ConditionTrue,
					Reason:  "AwaitingApproval",
					Message: fmt.Sprintf("%d %s decision(s) pending", n, pl.Category),
				})
			}
			return nil
		}); err != nil {
			return fmt.Errorf("apply agentsession pending-interaction status (session %s, requestRef %q): %w", key, pl.RequestRef, err)
		}
	}
	return p.reEmitInteractionRequest(env, pl)
}

// reEmitInteractionRequest re-publishes the request on OUT so the outbound relay
// renders it (and caches it for resurface). The payload is re-marshaled from the
// decoded value so the OUT envelope is a clean interaction_request.
func (p *Pipeline) reEmitInteractionRequest(env channelevents.Envelope, pl channelevents.InteractionRequestPayload) error {
	if err := channelevents.PublishOut(p.NATS.Publish, env.Session.Namespace, env.Session.Name,
		channelevents.KindInteractionRequest, pl); err != nil {
		return fmt.Errorf("re-emit out.interaction_request (session %s/%s, requestRef %q): %w",
			env.Session.Namespace, env.Session.Name, pl.RequestRef, err)
	}
	return nil
}

// approverSubjectFor derives the SpiceDB subject-set with standing to decide a
// category's interaction, keyed on its DeciderPolicy (NOT on the category name —
// generic). Session-set policies resolve to agentsession#approve; a
// DecideResourceOwners policy with a named resource resolves to that resource's
// #owner set; a policy without any fixed subject (requester / participant, or a
// resource-owner policy with no resource) returns "" (the server re-checks
// standing authoritatively regardless, and folds an empty resource set to the
// session approve-set). This populates PendingInteraction.ApproverSubject so
// `oap session approve`'s client-side pre-check has a subject to LookupSubjects.
func approverSubjectFor(cat channelinteractions.Category, pl channelevents.InteractionRequestPayload, ns, name string) string {
	switch cat.Deciders {
	case channelinteractions.DecideApprovers, channelinteractions.DecideOwner:
		return "agentsession:" + ns + "/" + name + "#approve"
	case channelinteractions.DecideResourceOwners:
		// Per-resource pool: holders of the resource's DECLARED approver
		// permission have standing to decide. Empty resources ⇒ the session
		// approve-set decides — left "" here so the server's authoritative fold
		// is not pre-empted.
		//
		// The permission travels on the ref rather than being rebuilt as "#owner"
		// here. This runs in channelsd, a different process from the runner that
		// resolved the pool when it raised the ask; hardcoding a relation name
		// meant the two could route to different subject-sets for the same
		// prompt, admitting a click the raiser never intended (or refusing one it
		// did). A ref with no permission named no per-resource pool.
		if len(pl.Resources) > 0 && pl.Resources[0].Permission != "" {
			return pl.Resources[0].Type + ":" + pl.Resources[0].ID + "#" + pl.Resources[0].Permission
		}
		return ""
	default:
		return ""
	}
}

// pendingConditionActive reports how many remaining PendingInteractions entries
// belong to a category whose PendingCondition equals cond, and whether any do.
// The generic clear paths use it to recompute a category's observable condition:
// True while any entry of that condition's category remains parked, False once the
// last resolves. Keyed on the condition (not the category name) so it stays correct
// even if two categories were ever to share one observable condition.
func pendingConditionActive(entries []spiceboxv1alpha1.PendingInteraction, cond string) (active bool, count int) {
	for _, e := range entries {
		if c, ok := channelinteractions.Get(e.Category); ok && c.PendingCondition == cond {
			count++
		}
	}
	return count > 0, count
}

// recomputePendingCondition sets or clears the observable condition owned by the
// resolved entry's category after it was removed from entries. No-op when the
// category is unregistered or declares no PendingCondition. Mirrors the deleted
// typed handlers' clear: False/AllResolved when the last entry of the category is
// gone, True/AwaitingApproval while others of the same category remain.
func recomputePendingCondition(cp *spiceboxv1alpha1.AgentSession, resolvedCategory string) {
	cat, ok := channelinteractions.Get(resolvedCategory)
	if !ok || cat.PendingCondition == "" {
		return
	}
	if active, n := pendingConditionActive(cp.Status.PendingInteractions, cat.PendingCondition); active {
		conditions.Set(cp, &cp.Status.Conditions, metav1.Condition{
			Type:    cat.PendingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  "AwaitingApproval",
			Message: fmt.Sprintf("%d %s decision(s) pending", n, resolvedCategory),
		})
	} else {
		conditions.Set(cp, &cp.Status.Conditions, metav1.Condition{
			Type:   cat.PendingCondition,
			Status: metav1.ConditionFalse,
			Reason: "AllResolved",
		})
	}
}

// agentDisplayNameFromFields extracts the agent display name if the publisher
// stamped it as an interaction Field labeled "Agent"; empty otherwise. Kept
// tolerant — the field is display-only and never load-bearing.
func agentDisplayNameFromFields(pl channelevents.InteractionRequestPayload) string {
	for _, f := range pl.Fields {
		if f.Label == "Agent" {
			return f.Value
		}
	}
	return ""
}

// HandleInteractionApplied clears the matching PendingInteractions entry when a
// timeout Applied (Outcome=expired) arrives on IN from the runner's gate-side
// timeout watcher. Timeout-only: the normal decision path clears its own entry
// inside HandleInteractionDecision, so this finds no matching RequestID and
// no-ops there. The entry and its category's observable condition are cleared
// together (see clearPendingInteraction).
func (p *Pipeline) HandleInteractionApplied(ctx context.Context, env channelevents.Envelope) error {
	if env.Kind != channelevents.KindInteractionApplied {
		return fmt.Errorf("HandleInteractionApplied: unexpected kind %q", env.Kind)
	}
	var pl channelevents.InteractionAppliedPayload
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		return fmt.Errorf("decode interaction applied payload (session %s/%s): %w",
			env.Session.Namespace, env.Session.Name, err)
	}
	// The lock serializes this timeout with a human decision on the same request
	// while the winning outcome is chosen, retained and published. It is released
	// (below) before the status clear, which needs no serialization of its own.
	unlock := sync.OnceFunc(p.lockInteraction(env.Session.Namespace, env.Session.Name, pl.RequestRef))
	defer unlock()
	// Read only to stop here, before anything is published, when the session is
	// gone; the clear below reads for itself.
	var sess spiceboxv1alpha1.AgentSession
	key := client.ObjectKey{Namespace: env.Session.Namespace, Name: env.Session.Name}
	if err := p.K8s.Get(ctx, key, &sess); err != nil {
		return fmt.Errorf("get session %s (requestRef %q): %w", key, pl.RequestRef, err)
	}

	// Timeout reports enter through IN only. Publish the retained winner after
	// serialization with human decisions; never send a competing live verdict.
	if pl.Outcome == channelevents.OutcomeExpired {
		cached := false
		if cat, ok := channelinteractions.Get(pl.Category); ok && cat.Resurface == channelinteractions.ResurfaceCached && p.Mem != nil {
			record, found, err := parkedprompt.Find(ctx, p.Mem, promptScope(key.Namespace, key.Name), pl.RequestRef)
			if err != nil {
				return err
			}
			cached = found
			if found {
				if !record.Resolved {
					frozen := pl
					frozen.AgentSessionRef = env.Session
					record, err = p.retainResolution(ctx, frozen)
					if err != nil {
						return err
					}
				}
				if len(record.Resolution) > 0 {
					var canonical channelevents.Envelope
					if err := json.Unmarshal(record.Resolution, &canonical); err != nil {
						return err
					}
					var winner channelevents.InteractionAppliedPayload
					if err := json.Unmarshal(canonical.Payload, &winner); err != nil {
						return err
					}
					if winner.Outcome != channelevents.OutcomeExpired {
						return nil
					}
					if record.ResolutionPending {
						if err := p.deliverInteractionResolution(ctx, record); err != nil {
							return err
						}
					}
				}
			}
		}
		if !cached {
			if err := channelevents.PublishOut(p.NATS.Publish, key.Namespace, key.Name, env.Kind, pl); err != nil {
				return err
			}
		}
	}
	// Resolved (timeout path) — never re-surface this prompt. Still under the
	// lock: the tombstone is what a competing decision reads.
	p.clearPendingPrompt(ctx, env.Session.Namespace, env.Session.Name, pl.RequestRef)
	// The outcome is settled and published, so the lock has done its job. The
	// status clear can spend over a second redoing itself (approvalStatusBackoff),
	// and every other request on this lock stripe would wait behind it; it needs
	// no serialization because it is locked on its own read and idempotent — a
	// competing clear of the same request finds the entry gone and no-ops.
	unlock()
	// A request the normal decision path already cleared is a no-op here.
	if err := p.clearPendingInteraction(ctx, key.Namespace, key.Name, pl.RequestRef); err != nil {
		return fmt.Errorf("apply agentsession pending-interaction status (session %s, requestRef %q): %w", key, pl.RequestRef, err)
	}
	return nil
}

// clearPendingInteraction removes the resolved entry from PendingInteractions
// and recomputes its category's observable condition from the entries that
// remain, in ONE write — so a session is never left with the condition True
// and no entry behind it. Both are derived from the queue as it is at the
// moment of the write (updateApprovalStatus): a request parked while this one
// was being cleared is kept, and keeps its condition True. A conflict redoes
// the whole read-modify-write from a fresh read; when the redo gives up the
// error is returned and logged with the session and request ref. Called from
// the normal decision path (HandleInteractionDecision, interaction_decision.go)
// after Applied has published, and from the timeout path
// (HandleInteractionApplied), so a resolved interaction never leaks a stranded
// durable entry.
// Idempotent: a matched-index-not-found is a no-op — the category never
// parked (a non-parking category like identity_choice/permission_request has
// no PendingInteractions entry at all), or the entry was already cleared
// (e.g. by HandleInteractionApplied's timeout path racing this one). Safe to
// call for every category unconditionally.
func (p *Pipeline) clearPendingInteraction(ctx context.Context, ns, name, requestID string) error {
	key := client.ObjectKey{Namespace: ns, Name: name}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("requestRef", requestID))
	_, err := updateApprovalStatus(ctx, p.K8s, key, func(sess *spiceboxv1alpha1.AgentSession) error {
		matchedIdx := -1
		for i, e := range sess.Status.PendingInteractions {
			if e.RequestID == requestID {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 {
			return nil
		}
		resolvedCategory := sess.Status.PendingInteractions[matchedIdx].Category
		sess.Status.PendingInteractions = append(
			sess.Status.PendingInteractions[:matchedIdx],
			sess.Status.PendingInteractions[matchedIdx+1:]...,
		)
		recomputePendingCondition(sess, resolvedCategory)
		return nil
	})
	return err
}
