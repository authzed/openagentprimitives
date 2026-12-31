package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

func TestDecodeStopRequest(t *testing.T) {
	payload, err := json.Marshal(channelevents.StopRequestPayload{RequestID: "r1", RequesterMention: "<@U1>"})
	require.NoError(t, err)
	env, err := json.Marshal(channelevents.Envelope{Payload: payload})
	require.NoError(t, err)

	got, ok := decodeStopRequest(env)
	require.True(t, ok)
	assert.Equal(t, runner.StopRequest{RequestID: "r1", RequesterMention: "<@U1>"}, got)

	_, ok = decodeStopRequest([]byte("not json"))
	assert.False(t, ok, "a malformed message is refused, not read as an empty stop")
}

func TestStoppedNotice(t *testing.T) {
	cases := []struct {
		name     string
		req      runner.StopRequest
		wantLead string
	}{
		{"with a mention: names who stopped it", runner.StopRequest{RequestID: "r1", RequesterMention: "<@U1>"}, "Stopped at <@U1>'s request"},
		{"without one: names nobody", runner.StopRequest{RequestID: "r1"}, "Stopped at a person's request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := runner.StoppedNotice(tc.req)
			assert.Equal(t, categories.SessionStopped, n.Category())
			assert.Equal(t, tc.wantLead, n.Args().Lead)
			_, err := n.Payload(channelevents.SessionRef{Namespace: "ns", Name: "s"}, "notice-session-stopped-r1")
			assert.NoError(t, err, "the notice is valid for its category")
		})
	}
}
