package slack

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelfeatures"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// TestFeatureSupportScopeUnionMatchesKnownScopes pins FeatureSupport's total
// scope union (via channelkinds.ScopesFor) to a known-good golden list.
//
// It guards INTERNAL consistency only, which is its limit: every entry below
// was copied from what FeatureSupport already said, so a scope that is wrong at
// the source is wrong here too and this test stays green.
// TestFeatureSupportDeclaresOnlyScopesSlackDefines (scope_vocabulary_test.go)
// is the check against Slack's own vocabulary.
//
// Before this test existed as written, it compared against the package-level
// requiredBotScopes var (scopes.go) — a second hand-maintained copy of the
// same scope list. That collapse (scopes.go, manifest.go now both generate
// from FeatureSupport via channelkinds.ScopesFor) removed the second copy,
// which would otherwise leave this test nothing to compare against. Rather
// than delete the guard — the only remaining structural check that
// FeatureSupport's union still equals what the runtime has always required —
// the known scope list is pinned here as test-only golden data instead of a
// second production list: an edit to FeatureSupport that silently drops or
// adds a scope (e.g. a channelfeatures entry losing its Scopes) must update
// this list deliberately, not by accident.
//
// This also covers map completeness: dropping a channelfeatures entry (e.g.
// AttachmentsInbound, and with it files:read) shrinks the union below the
// golden list and fails here, even though every other FeatureSupport test
// stays green.
func TestFeatureSupportScopeUnionMatchesKnownScopes(t *testing.T) {
	knownRequiredScopes := []string{
		"app_mentions:read",
		"chat:write",
		"chat:write.customize",
		"commands",
		"channels:history",
		"groups:history",
		"im:history",
		"im:write",
		"users:read",
		"users:read.email",
		"assistant:write",
		"files:write",
		"files:read",
		"channels:read",
		"groups:read",
	}
	got := channelkinds.ScopesFor(&Kind{}, channelfeatures.All())
	assert.ElementsMatch(t, knownRequiredScopes, got,
		"FeatureSupport's scope union changed; if intentional, update knownRequiredScopes here")
}

// TestApproverPresenceScopesAreRequestedButNeverRequired pins the two halves
// of how channels:read and groups:read are asked for. A NEW setup requests
// them, so its approvals can ask Slack who is in a channel. An app installed
// before they were requested must not be reported as missing anything: the
// required set — what ScopesValid is computed from — never contains a scope
// that only approver presence needs.
func TestApproverPresenceScopesAreRequestedButNeverRequired(t *testing.T) {
	presence := []string{"channels:read", "groups:read"}

	newSetup := manifestBotScopes(t, appManifestFor("demo-bot", selectedFeaturesFrom(nil)))
	for _, scope := range presence {
		assert.Contains(t, newSetup, scope, "a new app's manifest requests %s", scope)
	}

	cases := []struct {
		name  string
		class *spiceboxv1alpha1.AgentClass
	}{
		{name: "channel bound to no agent: not required", class: nil},
		{name: "agent with the default capabilities: not required", class: &spiceboxv1alpha1.AgentClass{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			features, err := channelfeatures.ActiveFor(tc.class)
			require.NoError(t, err)
			required := channelkinds.ScopesFor(&Kind{}, features)
			for _, scope := range presence {
				assert.NotContains(t, required, scope)
			}
			// An app installed before the presence scopes were requested
			// was granted what its features required and no more. Measured
			// against what a NEW setup for the same features asks for, it is
			// short of exactly the presence scopes — and measured against
			// what is REQUIRED, which is what ScopesValid reports, it is
			// short of nothing.
			granted := strings.Join(required, ",")
			requestedByNewSetup := channelkinds.ScopesFor(&Kind{}, append(features, channelfeatures.Recommended()...))
			assert.Equal(t, presence, missingScopes(granted, requestedByNewSetup),
				"precondition: the existing install really does lack the presence scopes")
			assert.Empty(t, missingScopes(granted, required),
				"and is still reported valid, because recommended scopes are never required")
		})
	}
}
