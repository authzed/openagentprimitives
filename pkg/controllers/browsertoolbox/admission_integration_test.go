//go:build integration

// Admission coverage for the BrowserToolbox CRD's validation rules, against a
// real API server. The rules are CEL, and CEL refuses an object whenever a rule
// ERRORS, not only when it evaluates false, so a rule that reads an optional
// field without guarding it turns into a refusal of every object that omits
// the field. That is only visible by actually submitting such an object.
package browsertoolbox_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

func TestBrowserToolbox_Admission(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()

	site := func(host string, unattended bool) spiceboxv1alpha1.BrowserSite {
		return spiceboxv1alpha1.BrowserSite{Host: host, Unattended: unattended}
	}
	cases := []struct {
		name        string
		access      spiceboxv1alpha1.BrowserAccess
		wantRefused string // a fragment of the refusal message; empty = admitted
	}{
		{
			name:   "allowlist with no sites at all: admitted",
			access: spiceboxv1alpha1.BrowserAccess{Mode: "allowlist"},
		},
		{
			name:   "allowlist fed only by its identity's sites, no explicit site: admitted",
			access: spiceboxv1alpha1.BrowserAccess{Mode: "allowlist", Identity: "web-creds", IdentitySites: true},
		},
		{
			name:   "blocklist with no sites: admitted",
			access: spiceboxv1alpha1.BrowserAccess{Mode: "blocklist"},
		},
		{
			name:   "allowlist with an attended site: admitted",
			access: spiceboxv1alpha1.BrowserAccess{Mode: "allowlist", Sites: []spiceboxv1alpha1.BrowserSite{site("example.com", false)}},
		},
		{
			name: "unattended site on an allowlist bound to an identity: admitted",
			access: spiceboxv1alpha1.BrowserAccess{
				Mode: "allowlist", Identity: "web-creds",
				Sites: []spiceboxv1alpha1.BrowserSite{site("example.com", true)},
			},
		},
		{
			name: "unattended site with no bound identity: refused",
			access: spiceboxv1alpha1.BrowserAccess{
				Mode:  "allowlist",
				Sites: []spiceboxv1alpha1.BrowserSite{site("example.com", true)},
			},
			wantRefused: "an unattended site requires",
		},
		{
			name: "unattended site on a blocklist: refused",
			access: spiceboxv1alpha1.BrowserAccess{
				Mode:  "blocklist",
				Sites: []spiceboxv1alpha1.BrowserSite{site("example.com", true)},
			},
			wantRefused: "an unattended site requires",
		},
		{
			name:        "identitySites without an identity: refused",
			access:      spiceboxv1alpha1.BrowserAccess{Mode: "allowlist", IdentitySites: true},
			wantRefused: "identitySites requires identity",
		},
		{
			name:        "an identity on a blocklist: refused",
			access:      spiceboxv1alpha1.BrowserAccess{Mode: "blocklist", Identity: "web-creds"},
			wantRefused: "blocklist",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tb := &spiceboxv1alpha1.BrowserToolbox{
				ObjectMeta: metav1.ObjectMeta{Name: "btb-admission-" + string(rune('a'+i)), Namespace: "default"},
				Spec:       spiceboxv1alpha1.BrowserToolboxSpec{Access: tc.access},
			}
			err := env.Client.Create(ctx, tb)
			if tc.wantRefused == "" {
				require.NoError(t, err, "a valid BrowserToolbox must be admitted")
				return
			}
			require.Error(t, err, "an invalid BrowserToolbox must be refused")
			assert.Contains(t, err.Error(), tc.wantRefused)
		})
	}

	// The same rules run on update. Removing a toolbox's last site must be
	// possible: it leaves the object with no sites key at all.
	t.Run("removing the last site from an existing toolbox: admitted", func(t *testing.T) {
		tb := allowlistToolbox("btb-admission-edit", "")
		require.NoError(t, env.Client.Create(ctx, tb))
		var live spiceboxv1alpha1.BrowserToolbox
		require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: tb.Name}, &live))
		live.Spec.Access.Sites = nil
		require.NoError(t, env.Client.Update(ctx, &live))
	})
}
