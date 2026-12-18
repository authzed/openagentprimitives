package browser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// TestOutboundAnchor pins that a browser Channel can be another Channel's
// output. The channel_id entry is load-bearing beyond routing: the outbound
// relay re-reads the Channel from the API server on every envelope of a session
// whose binding has none.
func TestOutboundAnchor(t *testing.T) {
	provider, ok := any(&Kind{}).(channelkinds.OutboundAnchorProvider)
	require.True(t, ok, "browser must be usable as a role=output Channel")

	t.Run("a named Channel anchors on its own namespace and name", func(t *testing.T) {
		key, external, err := provider.OutboundAnchor(&spiceboxv1alpha1.Channel{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "digest-view"},
		})
		require.NoError(t, err)
		assert.Equal(t, ChannelKey("team-a", "digest-view"), key)
		assert.Equal(t, map[string]string{"channel_id": "digest-view"}, external)
	})

	for name, ch := range map[string]*spiceboxv1alpha1.Channel{
		"nil Channel: refused":     nil,
		"unnamed Channel: refused": {},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := provider.OutboundAnchor(ch)
			assert.Error(t, err)
		})
	}
}
