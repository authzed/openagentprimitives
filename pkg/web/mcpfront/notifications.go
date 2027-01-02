package mcpfront

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/spicedb"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/registry"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/subjectresolve"
)

type ListNotificationsIn struct {
	Agent string `json:"agent,omitempty"`
}

// Notification identifies a current result. ID names the inbox row for the
// lifetime of a session, including across updates to that result.
type Notification struct {
	ID               string          `json:"id"`
	Kind             string          `json:"kind"`
	Namespace        string          `json:"namespace"`
	Name             string          `json:"name"`
	Agent            string          `json:"agent"`
	SessionStartedAt time.Time       `json:"sessionStartedAt"`
	ChannelKind      string          `json:"channelKind"`
	ChannelKey       string          `json:"channelKey"`
	Outcome          v1.OpeningBadge `json:"outcome"`
}

type ListNotificationsOut struct {
	Notifications []Notification `json:"notifications"`
	Truncated     bool           `json:"truncated,omitempty"`
}

// Reuse the trigger-author resolver's sole-user and ambiguity rules. The
// resolver only requests user relations. Cache results within this read so
// multiple results for one external account cost one fully consistent lookup.
type notificationRelations struct {
	authz AccessTokenAuthz
	cache map[string][]string
}

func (r notificationRelations) UserSubjects(ctx context.Context, typ, id, relation string) ([]string, error) {
	ref := typ + ":" + id + "#" + relation
	if users, ok := r.cache[ref]; ok {
		return users, nil
	}
	users, err := r.authz.LookupSubjects(ctx, ref)
	if err != nil {
		return nil, err
	}
	r.cache[ref] = users
	return users, nil
}

// opListNotifications is a bounded snapshot over the runner's persisted
// triggered-session status. A session reader is not necessarily the recipient.
// Resolve the verified trigger author again on each request, after the same
// read permission and token coverage checks used by list_sessions.
func opListNotifications(ctx context.Context, d Deps, act acting, in ListNotificationsIn) (ListNotificationsOut, error) {
	rows, truncated, err := coveredSessions(ctx, d, act, permReadTranscript)
	if err != nil {
		return ListNotificationsOut{}, err
	}
	sort.Slice(rows, func(i, j int) bool { return sessionNewer(rows[i].Sess, rows[j].Sess) })
	out := ListNotificationsOut{Notifications: []Notification{}, Truncated: truncated}
	relations := notificationRelations{authz: d.AccessTokenAuthz(), cache: make(map[string][]string)}
	for _, row := range rows {
		s := row.Sess
		ch, pin := s.Spec.InputChannel, s.Status.PinnedMessage
		if ch == nil || pin == nil || s.UID == "" || !s.DeletionTimestamp.IsZero() || (in.Agent != "" && in.Agent != s.Spec.Class) {
			continue
		}
		switch pin.Badge {
		case v1.OpeningBadgeClean, v1.OpeningBadgeProblemsFound, v1.OpeningBadgeCouldNotFinish:
		default:
			continue
		}
		raw := s.Annotations[v1.AnnotationTriggerOwnerSubject]
		if raw == "" {
			continue
		}
		kind, registered := registry.Get(ch.Kind)
		if !registered {
			continue
		}
		links, ok := kind.(channelkinds.SessionRelationLinker)
		if !ok {
			continue
		}
		typ, _, rel, err := spicedb.ParseSubject(raw)
		if err != nil {
			d.Logger().Info("mcpfront: skipping invalid trigger owner", "namespace", s.Namespace, "session", s.Name, "err", err.Error())
			continue
		}
		if !slices.Contains(links.SessionRelationLinks(), typ+"#"+rel) {
			continue
		}
		recipient, err := subjectresolve.Resolve(ctx, "trigger-author", subjectresolve.Env{
			Relations:          relations,
			SessionAnnotations: func(context.Context) (map[string]string, error) { return s.Annotations, nil },
		})
		if err != nil {
			d.Logger().Info("mcpfront: resolving notification recipient failed", "namespace", s.Namespace, "session", s.Name, "err", err.Error())
			return ListNotificationsOut{}, errors.New("could not resolve notification recipients")
		}
		if !recipient.SubjectProven || recipient.Subject == "" || recipient.Subject != act.Owner.String() {
			continue
		}
		// Never forward routing metadata, agent text, or URLs into an inbox.
		out.Notifications = append(out.Notifications, Notification{
			ID:               "trigger.result/" + string(s.UID),
			Kind:             "trigger.result",
			Namespace:        s.Namespace,
			Name:             s.Name,
			Agent:            s.Spec.Class,
			SessionStartedAt: sessionStartedAt(s),
			ChannelKind:      ch.Kind,
			ChannelKey:       ch.Key,
			Outcome:          pin.Badge,
		})
	}
	return out, nil
}

func handleListNotifications(d Deps) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		act, ok := actingFrom(req)
		if !ok {
			return unauthenticatedErr(), nil
		}
		var in ListNotificationsIn
		if err := decodeArgs(req, &in); err != nil {
			return toolErr("list_notifications: decode arguments: %v", err), nil
		}
		out, err := opListNotifications(ctx, d, act, in)
		if err != nil {
			return toolErr("list_notifications: %v", err), nil
		}
		return jsonResult(out)
	}
}
