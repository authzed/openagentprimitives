package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	chregistry "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/registry"
)

// The kinds are looked up in the real registry, so each row also covers the
// blank import the runner needs for that answer.
func TestBudgetExtensionOfferFor(t *testing.T) {
	offer := &metav1.Duration{Duration: 2 * time.Hour}
	binding := func(kind string) *spiceboxv1alpha1.ChannelBinding {
		return &spiceboxv1alpha1.ChannelBinding{Kind: kind}
	}
	cases := []struct {
		name            string
		channelAttached bool
		local           bool
		input, output   *spiceboxv1alpha1.ChannelBinding
		offer           *metav1.Duration
		want            time.Duration
		wantErr         error
	}{
		{name: "human-read channel with an offer: the offer", channelAttached: true, input: binding("fake"), offer: offer, want: 2 * time.Hour},
		{name: "scheduled input, human-read output: the offer", channelAttached: true, input: binding("bento"), output: binding("fake"), offer: offer, want: 2 * time.Hour},
		{name: "no offer: 0", channelAttached: true, input: binding("fake")},
		{name: "negative offer: 0", channelAttached: true, input: binding("fake"), offer: &metav1.Duration{Duration: -time.Hour}},
		{name: "not channel-attached: 0", input: binding("fake"), offer: offer},
		{name: "local mode: 0", channelAttached: true, local: true, input: binding("fake"), offer: offer},
		{name: "no binding: 0", channelAttached: true, offer: offer},
		{name: "kind no person reads: 0", channelAttached: true, input: binding("github"), offer: offer},
		{name: "another session's channel: 0", channelAttached: true, input: binding("agent"), offer: offer},
		{name: "unregistered kind: 0 and an error to log", channelAttached: true, input: binding("no-such-kind"), offer: offer, wantErr: chregistry.ErrUnknownKind},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &spiceboxv1alpha1.AgentSession{}
			sess.Spec.InputChannel, sess.Spec.OutputChannel = tc.input, tc.output
			sess.Status.BudgetExtensionOffer = tc.offer
			got, err := runner.BudgetExtensionOfferFor(sess, tc.channelAttached, tc.local, chregistry.DeliversToHuman)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.want, got)
		})
	}
}
