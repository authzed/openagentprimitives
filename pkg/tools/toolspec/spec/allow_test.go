package spec_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/spec"
)

func TestAllowsSubcommand(t *testing.T) {
	cases := []struct {
		name  string
		allow []string
		path  []string
		want  bool
	}{
		{name: "listed single-segment path: admitted", allow: []string{"log", "diff"}, path: []string{"diff"}, want: true},
		{name: "listed nested path: admitted", allow: []string{"pr view"}, path: []string{"pr", "view"}, want: true},
		{name: "unlisted path: refused", allow: []string{"pr view"}, path: []string{"pr", "create"}, want: false},
		{name: "prefix of a listed path: refused", allow: []string{"pr view"}, path: []string{"pr"}, want: false},
		{name: "empty list: admits nothing", allow: []string{}, path: []string{"log"}, want: false},
		{name: "nil list: admits nothing", allow: nil, path: []string{"log"}, want: false},
		{name: "bare binary listed as the empty string: admitted", allow: []string{""}, path: nil, want: true},
		{name: "bare binary against an empty list: refused", allow: []string{}, path: nil, want: false},
		{name: "entry with stray whitespace: refused, matching is exact", allow: []string{" log"}, path: []string{"log"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, spec.AllowsSubcommand(tc.allow, tc.path))
			assert.Equal(t, tc.want, spec.AllowsSubcommandNamed(tc.allow, strings.Join(tc.path, " ")),
				"the path and the name it joins to must get the same answer")
		})
	}
}
