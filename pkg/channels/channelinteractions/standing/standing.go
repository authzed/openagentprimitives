// Package standing is the one definition of who may decide an interaction
// request. The channelsd decision pipe refuses a click with it; webd refuses
// to show a request's private detail with it.
package standing

import (
	"context"
	"fmt"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// Checks are the authorization questions that decide whether a person
// may decide an interaction request. The decision pipe answers them with its
// authz engine; webd answers the same questions with its own SpiceDB client to
// decide who may see a request's private detail.
type Checks interface {
	CheckApproverAuthorized(ctx context.Context, scope authz.SessionRef, resources []authz.ApproverResourceRef, canonicalID identity.CanonicalUserID) (bool, error)
	CheckSessionInteract(ctx context.Context, scope authz.SessionRef, canonicalID identity.CanonicalUserID, fullyConsistent bool) (bool, error)
	CheckOnResource(ctx context.Context, resType, resID, permission string, canonicalID identity.CanonicalUserID, fullyConsistent bool) (bool, error)
}

// Question is one "may this person decide this request?" question.
type Question struct {
	Session    authz.SessionRef
	RequestRef string
	Category   channelinteractions.Category
	// Request is the request as raised, from the durable parked-prompt record
	// or the live cache; nil when neither has it.
	Request *channelevents.InteractionRequestPayload
	// Decider is the person, canonical.
	Decider identity.CanonicalUserID
	// RecoverResources returns the resources a DecideResourceOwners request
	// names when Request does not carry them, from the durable approval record.
	// ok=false means they cannot be recovered, which refuses.
	RecoverResources func(ctx context.Context) (resources []authz.ApproverResourceRef, ok bool)
}

// Decider answers whether q.Decider may decide the request, by the
// category's declared DeciderPolicy. It is THE definition of standing: the
// decision pipe refuses a click with it, and webd refuses to show a request's
// private detail (its page screenshot) with it, so the two cannot disagree
// about who may see what they may decide.
//
// refusal is "" when the decider has standing, and otherwise the sentence the
// decision pipe tells the clicker. err is a check that could not be answered;
// a caller treats it as a refusal and says so in its log, never as standing.
func Decider(ctx context.Context, checks Checks, q Question) (refusal string, err error) {
	switch q.Category.Deciders {
	case channelinteractions.DecideOwner, channelinteractions.DecideApprovers:
		// Both policies resolve through the unified approver seam today: nil
		// resources = session approve-set (owner-derived).
		authorized, err := checks.CheckApproverAuthorized(ctx, q.Session, nil, q.Decider)
		if err != nil {
			return "", fmt.Errorf("standing check errored (category %s): %w", q.Category.Name, err)
		}
		if !authorized {
			return "you are not authorized to decide this request", nil
		}
		return "", nil
	case channelinteractions.DecideRequester:
		// Canonicalization here does not opt into AllowSynthetic, so an
		// email-less requester (a guest or foreign-workspace identity) can never
		// canonicalize and can therefore never decide their own prompt — a
		// fail-closed default. A future guest-addressed category that needs this
		// must opt into synthetic identity explicitly, here.
		if q.Request == nil || q.Request.Audience.Requester == nil {
			return "the original request is no longer available; your standing could not be verified", nil
		}
		r := q.Request.Audience.Requester
		reqCanon, err := identity.FromExternal(identity.Kind(r.Kind), identity.TeamScope(r.TeamScope),
			identity.RawExternalID(r.ExternalID), identity.Email(r.Email)).Canonical()
		if err != nil || reqCanon != q.Decider {
			return "this request was addressed to someone else", nil
		}
		return "", nil
	case channelinteractions.DecideParticipant:
		allowed, err := checks.CheckSessionInteract(ctx, q.Session, q.Decider, true)
		if err != nil {
			return "", fmt.Errorf("standing check errored (category %s): %w", q.Category.Name, err)
		}
		if !allowed {
			return "you are not a participant of this session", nil
		}
		return "", nil
	case channelinteractions.DecidePlatformAdmin:
		// Asked of the platform singleton's start_session area (can_admin
		// arm) with full consistency — an admin may have been granted
		// moments before their click. Deliberately NOT the class's own
		// agentclass#start_session: its `starter` relation is the per-guest
		// start override, and a guest allowed to start must not thereby
		// admit other guests.
		authorized, err := checks.CheckOnResource(ctx, "platform", "platform", "start_session", q.Decider, true)
		if err != nil {
			return "", fmt.Errorf("platform-admin standing check errored (category %s): %w", q.Category.Name, err)
		}
		if !authorized {
			return "only a platform admin can decide this request", nil
		}
		return "", nil
	case channelinteractions.DecideResourceOwners:
		// The decider must be an #owner of at least one resource named in the
		// request. Resolve that resource set from the request when it is in
		// hand, else from the durable approval record (cross-restart).
		var resources []authz.ApproverResourceRef
		ok := false
		if q.Request != nil {
			resources = make([]authz.ApproverResourceRef, 0, len(q.Request.Resources))
			for _, r := range q.Request.Resources {
				resources = append(resources, authz.ApproverResourceRef{Type: r.Type, ID: r.ID, Permission: r.Permission})
			}
			ok = true
		} else if q.RecoverResources != nil {
			resources, ok = q.RecoverResources(ctx)
		}
		if !ok {
			// The resource set is genuinely unrecoverable — neither the request
			// nor the durable record has it. Fail closed; NEVER fall through
			// with an empty set, which CheckApproverAuthorized would fold into
			// the session-approve gate and let a session owner self-approve
			// access to a resource they don't own. This is distinct from a
			// request whose Resources are legitimately empty (ok with an empty
			// slice), which folds to the session gate on purpose.
			return "standing could not be verified", nil
		}
		authorized, err := checks.CheckApproverAuthorized(ctx, q.Session, resources, q.Decider)
		if err != nil {
			return "", fmt.Errorf("resource-owner standing check errored (category %s): %w", q.Category.Name, err)
		}
		if !authorized {
			return "you are not an owner of the affected resource", nil
		}
		return "", nil
	default:
		return "", fmt.Errorf("category %q has unknown decider policy %q", q.Category.Name, q.Category.Deciders)
	}
}
