package authz_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/authz"
)

func TestPermissionDenialPredicates(t *testing.T) {
	check := func(mode authz.EnforceMode) *authz.PermissionCheck {
		return &authz.PermissionCheck{ResourceType: "tracker_issue", Permission: "view", EnforceMode: mode}
	}
	cases := []struct {
		name string
		perm authz.Permission
		// wantAsks is DenialAsks; wantProceeds is PermissiveProceeds under the
		// permission's own declared override.
		wantAsks     bool
		wantOverride authz.EnforceMode
		wantProceeds bool
	}{
		{
			name: "readonly with a check: asks, permissive proceeds",
			perm: authz.Permission{StateImpact: authz.Readonly, Check: check("")}, wantAsks: true, wantProceeds: true,
		},
		{
			name: "readwrite with a check: asks, permissive proceeds",
			perm: authz.Permission{StateImpact: authz.Readwrite, Check: check(authz.EnforceInherit)}, wantAsks: true, wantProceeds: true,
		},
		{
			name: "readonly with no check: nothing an approver could grant, so it does not ask",
			perm: authz.Permission{StateImpact: authz.Readonly}, wantProceeds: true,
		},
		{
			name:     "readonly marked enforceMode always: asks, permissive does not proceed",
			perm:     authz.Permission{StateImpact: authz.Readonly, Check: check(authz.EnforceAlways)},
			wantAsks: true, wantOverride: authz.EnforceAlways,
		},
		{
			name: "external with a check: asks, permissive does not proceed",
			perm: authz.Permission{StateImpact: authz.External, Check: check("")}, wantAsks: true,
		},
		{
			name: "external with no check: still asks on every call",
			perm: authz.Permission{StateImpact: authz.External}, wantAsks: true,
		},
		{
			name: "passthrough: never asks",
			perm: authz.Permission{StateImpact: authz.Passthrough}, wantProceeds: true,
		},
		{
			name: "stateless: never asks",
			perm: authz.Permission{StateImpact: authz.Stateless}, wantProceeds: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantAsks, tc.perm.DenialAsks(), "DenialAsks")
			assert.Equal(t, tc.wantOverride, tc.perm.DeclaredEnforceOverride(), "DeclaredEnforceOverride")
			assert.Equal(t, tc.wantProceeds, tc.perm.PermissiveProceeds(tc.perm.DeclaredEnforceOverride()), "PermissiveProceeds")
		})
	}

	readonly := authz.Permission{StateImpact: authz.Readonly, Check: check("")}
	assert.False(t, readonly.PermissiveProceeds(authz.EnforceAlways),
		"an override stamped on the result at run time is honored even when the check did not declare it")
}
