package bento_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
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

// TestDescribeTrigger_ReachedThroughTheRegistry pins the two lookups the rest
// of the system uses: the pipeline's opening derivation, and the registry
// predicate the runner gates the opening-summary surface on.
func TestDescribeTrigger_ReachedThroughTheRegistry(t *testing.T) {
	_, ok := registry.TriggerDescriberFor("bento")
	require.True(t, ok, "the registered bento kind must be a TriggerDescriber")

	opening, ok := outputbind.SessionOpening(scheduleChannel("weekly-digest", "168h"), "cron:weekly-digest:1", "", nil)
	require.True(t, ok, "a scheduled session must get an opening line")
	assert.Equal(t, "Scheduled run of weekly-digest (168h)", opening)
}
