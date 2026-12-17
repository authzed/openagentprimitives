package directcred_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/platform/identity/directcred"
)

func TestCheckLoginHost(t *testing.T) {
	cases := []struct {
		host    string
		wantErr bool
	}{
		{host: "com", wantErr: true},
		{host: "co.uk", wantErr: true},
		{host: "github.io", wantErr: true},
		{host: "localhost", wantErr: true},
		{host: "1.2.3.4", wantErr: true},
		{host: "::1", wantErr: true},
		{host: "example.com", wantErr: false},
		{host: "a.b.example.co.uk", wantErr: false},
		{host: "someone.github.io", wantErr: false},
		{host: "intranet.corp", wantErr: false},
	}
	for _, tc := range cases {
		name := tc.host + ": allowed"
		if tc.wantErr {
			name = tc.host + ": refused"
		}
		t.Run(name, func(t *testing.T) {
			err := directcred.CheckLoginHost(tc.host)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
