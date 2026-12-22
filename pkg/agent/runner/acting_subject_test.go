package runner

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// ActingSubject is who a document revision written now is attributed to: the
// requester of the current turn where there is one, otherwise the subject the
// session runs as. Every value is a full subject reference, never a bare
// canonical, because the author record is read by people looking it up.
// loop_acting_subject_test.go drives the same answer through Run.
func TestActingSubject(t *testing.T) {
	cases := []struct {
		name           string
		mode           string
		userlessInput  bool
		currentReq     string
		startedBy      string
		serviceSubject string
		// opener is the author of the inbound that opened the current turn.
		opener string
		want   string
	}{
		{
			name: "a turn's requester wins", mode: "currentRequester",
			startedBy: fixtureStarter, opener: "user:" + fixtureRequester,
			want: "user:" + fixtureRequester,
		},
		{
			// startedBy mode freezes the AUTHORIZATION subject at the starter;
			// attribution still names whoever asked.
			name: "startedBy mode: still the turn's requester", mode: "startedBy",
			startedBy: fixtureStarter, opener: "user:" + fixtureRequester,
			want: "user:" + fixtureRequester,
		},
		{
			// The current-requester annotation is restamped by every inbound,
			// so it names whoever spoke last, not who the session runs as.
			name: "no requester for the turn: the session's starter, not the last requester", mode: "currentRequester",
			currentReq: fixtureRequester, startedBy: fixtureStarter,
			want: "user:" + fixtureStarter,
		},
		{
			name: "no requester and no starter: not the last requester either", mode: "currentRequester",
			currentReq: fixtureRequester,
			want:       "",
		},
		{
			name: "scheduled session: its service subject", mode: "currentRequester",
			userlessInput: true, serviceSubject: fixtureServiceSubject,
			want: fixtureServiceSubject,
		},
		{
			name: "userless session with no declared service: the session itself", mode: "currentRequester",
			userlessInput: true,
			want:          "agentsession:default/demo-session",
		},
		{
			name: "nobody at all: empty, so the write is refused", mode: "currentRequester",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &Loop{AuthzCli: noopAuthzClient{}}
			l.ResolveAuthSubjects(
				sessionWithAnnotations(t, tc.currentReq, tc.startedBy, tc.serviceSubject),
				classForSubjectResolution(t, tc.mode, tc.userlessInput),
			)
			l.turnOpener = identity.Subject(tc.opener)
			assert.Equal(t, tc.want, l.ActingSubject())
		})
	}
}

// Who spoke last is not who asked for the turn: a speaker recorded for
// display (lastInboundAuthor) never becomes the acting subject.
func TestActingSubjectIgnoresTheLastSpeaker(t *testing.T) {
	l := &Loop{AuthzCli: noopAuthzClient{}}
	l.ResolveAuthSubjects(
		sessionWithAnnotations(t, "", "", fixtureServiceSubject),
		classForSubjectResolution(t, "currentRequester", true),
	)
	l.lastInboundAuthor = identity.Subject("user:" + fixtureRequester)
	assert.Equal(t, fixtureServiceSubject, l.ActingSubject())
}

// With the authz layer off nothing resolves an auth subject, but attribution
// does not depend on it: the run-as subject and a turn's requester are both
// still known.
func TestActingSubjectWithAuthzDisabled(t *testing.T) {
	l := &Loop{}
	assert.Equal(t, "", l.ActingSubject())
	l.ResolveAuthSubjects(
		sessionWithAnnotations(t, "", fixtureStarter, ""),
		classForSubjectResolution(t, "currentRequester", false),
	)
	assert.Equal(t, "user:"+fixtureStarter, l.ActingSubject())
	l.turnOpener = identity.Subject("user:" + fixtureRequester)
	assert.Equal(t, "user:"+fixtureRequester, l.ActingSubject())
}
