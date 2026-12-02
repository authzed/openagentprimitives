package bento_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/bento"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/outputbind"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/registry"
)

// scheduleChannel builds a role=input bento Channel firing on interval.
func scheduleChannel(name, interval string) *spiceboxv1alpha1.Channel {
	return &spiceboxv1alpha1.Channel{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.ChannelSpec{
			Kind: "bento",
			Role: spiceboxv1alpha1.ChannelRoleInput,
			Bento: &spiceboxv1alpha1.BentoChannelConfig{
				Generate: &spiceboxv1alpha1.BentoGenerateConfig{
					Mapping:  `root = "send the weekly digest"`,
					Interval: interval,
				},
			},
		},
	}
}

// TestDescribeTrigger pins the line that opens a scheduled session's thread.
// A cron tick carries no message from a person, so without this line the
// thread is rooted by the agent's first output — and a run that sends a single
// reply lands as a bare top-level message with no thread under it.
func TestDescribeTrigger(t *testing.T) {
	cases := []struct {
		name string
		ch   *spiceboxv1alpha1.Channel
		key  string
		want string
		ok   bool
	}{
		{
			name: "cron schedule: names the Channel and its schedule",
			ch:   scheduleChannel("weekly-digest", "0 9 * * MON"),
			key:  "cron:weekly-digest:1700000000000000000",
			want: "Scheduled run of weekly-digest (0 9 * * MON)",
			ok:   true,
		},
		{
			name: "forced routing key: still describable, the Channel names the schedule",
			ch:   scheduleChannel("weekly-digest", "168h"),
			key:  "digest-thread",
			want: "Scheduled run of weekly-digest (168h)",
			ok:   true,
		},
		{
			name: "blank interval: names the Channel alone",
			ch:   scheduleChannel("weekly-digest", "  "),
			key:  "cron:weekly-digest:1",
			want: "Scheduled run of weekly-digest",
			ok:   true,
		},
		{
			name: "nil Channel: refused",
			ch:   nil,
			key:  "cron:weekly-digest:1",
		},
		{
			name: "Channel with no generate block: refused",
			ch: &spiceboxv1alpha1.Channel{
				ObjectMeta: metav1.ObjectMeta{Name: "weekly-digest"},
				Spec:       spiceboxv1alpha1.ChannelSpec{Kind: "bento"},
			},
			key: "cron:weekly-digest:1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := bento.Kind{}.DescribeTrigger(tc.ch, tc.key, "", nil)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDescribeTrigger_ReachedThroughTheRegistry pins the lookup the rest of the
// system uses — the pipeline's opening derivation, which resolves the kind by
// the Channel's own name — for both shapes of bento Channel: one with a
// schedule gets its line, and one without gets none, so the session created
// from it carries no opening and is offered nothing that edits one.
func TestDescribeTrigger_ReachedThroughTheRegistry(t *testing.T) {
	k, ok := registry.Get("bento")
	require.True(t, ok, "the bento kind must be registered")
	_, ok = k.(channelkinds.TriggerDescriber)
	require.True(t, ok, "the registered bento kind must be a TriggerDescriber")

	opening, ok := outputbind.SessionOpening(scheduleChannel("weekly-digest", "168h"), "cron:weekly-digest:1", "", nil)
	require.True(t, ok, "a scheduled session must get an opening line")
	assert.Equal(t, "Scheduled run of weekly-digest (168h)", opening)

	unscheduled := scheduleChannel("inbound-hook", "168h")
	unscheduled.Spec.Bento.Generate = nil
	opening, ok = outputbind.SessionOpening(unscheduled, "hook:inbound-hook:1", "", nil)
	assert.False(t, ok, "a bento Channel with no schedule has nothing to name, so its sessions get no opening line")
	assert.Empty(t, opening)
}
