package mcpfront

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/spicedb"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github"
)

func noticeSession(name string) *v1.AgentSession {
	s := sessionFixture("team", name, "worker")
	s.UID = "uid-1"
	s.Annotations = map[string]string{v1.AnnotationTriggerOwnerSubject: "github_user:42#user"}
	s.Spec.InputChannel = &v1.ChannelBinding{Kind: "github", Key: "example", External: map[string]string{"token": "private"}}
	s.Status.PinnedMessage = &v1.PinnedMessageStatus{Badge: v1.OpeningBadgeProblemsFound, Body: "private", Reason: "private", Link: "https://private.invalid"}
	return s
}

func noticeDeps(t *testing.T, s *v1.AgentSession) *fakeOpsDeps {
	t.Helper()
	d := newOpsFakeDeps(t, newOpsTestClient(t, s))
	d.lookupSessions.Refs = []spicedb.SessionRef{{Namespace: s.Namespace, Name: s.Name}}
	d.authz.coveredClasses = map[string]bool{"team/worker": true}
	d.authz.subjects = []string{opsTestOwner().String()}
	return d
}

func TestListNotifications(t *testing.T) {
	ctx := context.Background()
	act := opsTestActing()
	d := noticeDeps(t, noticeSession("first"))
	d.lookupSessions.Truncated = true
	list := func() ListNotificationsOut {
		t.Helper()
		out, err := opListNotifications(ctx, d, act, ListNotificationsIn{})
		require.NoError(t, err)
		return out
	}
	out := list()
	require.True(t, out.Truncated)
	require.Len(t, out.Notifications, 1)
	require.Equal(t, "trigger.result", out.Notifications[0].Kind)
	require.Equal(t, v1.OpeningBadgeProblemsFound, out.Notifications[0].Outcome)
	require.Equal(t, "example", out.Notifications[0].ChannelKey)
	require.Equal(t, []string{"github_user:42#sole_user"}, d.authz.subjectQueries)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "private")
	require.NotContains(t, string(raw), "github_user")
	require.Equal(t, out, list())
	for _, linked := range [][]string{nil, {"bob"}, {"alice", "bob"}} {
		d.authz.subjects = linked
		require.Empty(t, list().Notifications)
	}
	d.authz.subjectErr = errors.New("private error")
	_, err = opListNotifications(ctx, d, act, ListNotificationsIn{})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
}

func TestListNotificationsFiltersBeforeRecipientLookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1.AgentSession)
	}{
		{"unknown owner", func(s *v1.AgentSession) { s.Annotations = nil }},
		{"invalid owner", func(s *v1.AgentSession) { s.Annotations[v1.AnnotationTriggerOwnerSubject] = "user:alice" }},
		{"wrong relation", func(s *v1.AgentSession) { s.Annotations[v1.AnnotationTriggerOwnerSubject] = "github_user:42#other" }},
		{"pending", func(s *v1.AgentSession) { s.Status.PinnedMessage.Badge = v1.OpeningBadgeInProgress }},
		{"no projection", func(s *v1.AgentSession) { s.Status.PinnedMessage = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := noticeSession("first")
			tc.change(s)
			d := noticeDeps(t, s)
			out, err := opListNotifications(t.Context(), d, opsTestActing(), ListNotificationsIn{})
			require.NoError(t, err)
			require.Empty(t, out.Notifications)
			require.Empty(t, d.authz.subjectQueries)
		})
	}
	d := noticeDeps(t, noticeSession("first"))
	assertEmpty := func(agent string) {
		t.Helper()
		out, err := opListNotifications(t.Context(), d, opsTestActing(), ListNotificationsIn{Agent: agent})
		require.NoError(t, err)
		require.Empty(t, out.Notifications)
		require.Empty(t, d.authz.subjectQueries)
	}
	assertEmpty("different")
	d.authz.coveredClasses = nil
	assertEmpty("")
	d.authz.coveredClasses = map[string]bool{"team/worker": true}
	d.lookupSessions.Refs = nil
	assertEmpty("")
	d.authz.mirrorDecision = func(string) (bool, error) { return false, nil }
	d.lookupCalls = 0
	assertEmpty("")
	require.Zero(t, d.lookupCalls)
}

func TestNotificationsShareIdentityLookupWithinOneRead(t *testing.T) {
	first, second := noticeSession("a"), noticeSession("b")
	first.Status.PinnedMessage.Badge = v1.OpeningBadgeCouldNotFinish
	second.UID = "uid-2"
	second.Status.PinnedMessage.Badge = v1.OpeningBadgeClean
	d := noticeDeps(t, first)
	require.NoError(t, d.k8s.Create(t.Context(), second))
	d.lookupSessions.Refs = []spicedb.SessionRef{{Namespace: "team", Name: "b"}, {Namespace: "team", Name: "a"}}
	out, err := opListNotifications(t.Context(), d, opsTestActing(), ListNotificationsIn{})
	require.NoError(t, err)
	require.Len(t, out.Notifications, 2)
	require.Equal(t, v1.OpeningBadgeCouldNotFinish, out.Notifications[0].Outcome)
	require.Equal(t, v1.OpeningBadgeClean, out.Notifications[1].Outcome)
	require.NotEqual(t, out.Notifications[0].ID, out.Notifications[1].ID)
	require.Len(t, d.authz.subjectQueries, 1)
}
