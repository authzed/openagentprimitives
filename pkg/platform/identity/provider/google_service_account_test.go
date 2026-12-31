package provider_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/platform/identity/provider"
)

func TestGoogleServiceAccount_TokenShape(t *testing.T) {
	p, ok := provider.ByID("google-service-account")
	require.True(t, ok, "google-service-account not found")
	assert.Equal(t, "bearer", p.Shape)

	cases := []struct {
		name, token string
		wantErr     bool
	}{
		{name: "multi-line key file is accepted", token: "{\n  \"type\": \"service_account\",\n  \"project_id\": \"demo\"\n}\n"},
		{name: "single-line key is accepted", token: `{"project_id":"demo","type":"service_account"}`},
		{name: "a person's application-default login is refused", token: `{"type": "authorized_user", "refresh_token": "x"}`, wantErr: true},
		{name: "an OAuth client file is refused", token: `{"installed": {"client_id": "x"}}`, wantErr: true},
		{name: "an access token is refused", token: "ya29.example", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := provider.ValidateToken(*p, tc.token)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}
