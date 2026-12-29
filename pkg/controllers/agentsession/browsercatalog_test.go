// Pure-function tests for the browser catalog's guards: the size cap that
// keeps a listing within what AgentSession status can hold, and the
// verified-identity precondition for listing at all.
package agentsession_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/directcred"
)

func catalogRefs(n, hostsEach int) []directcred.Ref {
	refs := make([]directcred.Ref, n)
	for i := range refs {
		hosts := make([]directcred.Host, hostsEach)
		for j := range hosts {
			hosts[j] = directcred.Host{Name: fmt.Sprintf("h%d.site%d.example.com", j, i)}
		}
		refs[i] = directcred.Ref{ID: fmt.Sprintf("login-%d", i), Label: "L", Hosts: hosts}
	}
	return refs
}

func TestCheckBrowserCatalogSize(t *testing.T) {
	cases := []struct {
		name     string
		refs     []directcred.Ref
		wantErr  bool
		wantText string
	}{
		{name: "at the login cap with hosts at their cap: accepted", refs: catalogRefs(agentsession.MaxBrowserCatalogLogins, agentsession.MaxBrowserLoginHosts)},
		{name: "one login over the cap: terminal, names count and cap", refs: catalogRefs(agentsession.MaxBrowserCatalogLogins+1, 1), wantErr: true,
			wantText: fmt.Sprintf("%d logins, more than the %d", agentsession.MaxBrowserCatalogLogins+1, agentsession.MaxBrowserCatalogLogins)},
		{name: "one login with too many hosts: terminal, names the login", refs: catalogRefs(1, agentsession.MaxBrowserLoginHosts+1), wantErr: true,
			wantText: `login "login-0"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := agentsession.CheckBrowserCatalogSizeForTest(tc.refs)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, agentsession.IsBrowserCatalogTerminalForTest(err), "an oversize catalog fails the session, it does not requeue")
			assert.Contains(t, err.Error(), tc.wantText)
		})
	}
}

func TestCheckIdentityVerified(t *testing.T) {
	const tokFP = "fp-current"
	verified := func(mut func(*spiceboxv1alpha1.AgentIdentity)) *spiceboxv1alpha1.AgentIdentity {
		id := &spiceboxv1alpha1.AgentIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: "ident", Generation: 3},
			Status: spiceboxv1alpha1.AgentIdentityStatus{
				ObservedGeneration: 3,
				Conditions: []metav1.Condition{{
					Type: spiceboxv1alpha1.AgentIdentityConditionValid, Status: metav1.ConditionTrue,
					Reason: spiceboxv1alpha1.ReasonAllReferencesResolve,
				}},
				PinnedVaults: []spiceboxv1alpha1.PinnedVault{{Credential: "logins", VaultID: "v", VaultName: "V", TokenFingerprint: tokFP}},
			},
		}
		if mut != nil {
			mut(id)
		}
		return id
	}
	cases := []struct {
		name    string
		id      *spiceboxv1alpha1.AgentIdentity
		wantErr bool
	}{
		{name: "Valid=True, current generation, pin on the current token: may list", id: verified(nil)},
		{name: "no pin at all (a source with no vault): may list", id: verified(func(id *spiceboxv1alpha1.AgentIdentity) { id.Status.PinnedVaults = nil })},
		{name: "a pin for another credential only: may list", id: verified(func(id *spiceboxv1alpha1.AgentIdentity) { id.Status.PinnedVaults[0].Credential = "other" })},
		{name: "no Valid condition yet: refused", id: verified(func(id *spiceboxv1alpha1.AgentIdentity) { id.Status.Conditions = nil }), wantErr: true},
		{name: "Valid=False: refused", id: verified(func(id *spiceboxv1alpha1.AgentIdentity) { id.Status.Conditions[0].Status = metav1.ConditionFalse }), wantErr: true},
		{name: "spec edited since the status was written: refused", id: verified(func(id *spiceboxv1alpha1.AgentIdentity) { id.Generation = 4 }), wantErr: true},
		{name: "pin made against an older token: refused", id: verified(func(id *spiceboxv1alpha1.AgentIdentity) { id.Status.PinnedVaults[0].TokenFingerprint = "fp-old" }), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := agentsession.CheckIdentityVerifiedForTest(tc.id, "logins", tokFP)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.False(t, agentsession.IsBrowserCatalogTerminalForTest(err), "an unverified identity requeues; it does not fail the session")
		})
	}
}

// TestBrowserCatalogCapsMatchCRD pins the code caps to the CRD's MaxItems
// markers. If they drift apart, a listing the code accepts can be one the
// apiserver refuses, and the status write then fails on every requeue.
func TestBrowserCatalogCapsMatchCRD(t *testing.T) {
	raw, err := os.ReadFile("../../../config/crds/agentprimitives.authzed.com_agentsessions.yaml")
	require.NoError(t, err, "read the generated AgentSession CRD")
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	require.NotEmpty(t, crd.Spec.Versions)

	schema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	require.NotNil(t, schema)
	browsers := schema.Properties["status"].Properties["resolvedBrowserToolboxes"].Items
	require.NotNil(t, browsers, "status.resolvedBrowserToolboxes has an items schema")
	catalog := browsers.Schema.Properties["catalog"]
	require.NotNil(t, catalog.MaxItems, "catalog carries a MaxItems marker")
	assert.EqualValues(t, agentsession.MaxBrowserCatalogLogins, *catalog.MaxItems)
	require.NotNil(t, catalog.Items)
	hosts := catalog.Items.Schema.Properties["hosts"]
	require.NotNil(t, hosts.MaxItems, "catalog[].hosts carries a MaxItems marker")
	assert.EqualValues(t, agentsession.MaxBrowserLoginHosts, *hosts.MaxItems)
}
