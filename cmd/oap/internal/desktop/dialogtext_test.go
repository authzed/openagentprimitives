package desktop_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
)

func TestFlattenDialogText(t *testing.T) {
	long := strings.Repeat("é", 600)
	cases := []struct {
		name, in, want string
	}{
		{name: "plain text: unchanged", in: "install failed: boom", want: "install failed: boom"},
		{name: "newlines and tabs: flattened to single spaces", in: "line one\n\n\tline two\r\nthree", want: "line one line two three"},
		{name: "other control chars: dropped to spaces, not passed to osascript", in: "a\x00b\x1bc\x7fd", want: "a b c d"},
		{name: "leading/trailing whitespace: trimmed", in: "  \n x \n ", want: "x"},
		{name: "format runes: RLO, zero-width space and BOM become spaces", in: "safe\u202Eexe.txt\u200Bx\uFEFFy", want: "safe exe.txt x y"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, desktop.FlattenDialogText(tc.in, 500))
		})
	}

	t.Run("over the cap: truncated by runes with an ellipsis, still valid UTF-8", func(t *testing.T) {
		got := desktop.FlattenDialogText(long, 500)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, 500+1, utf8.RuneCountInString(got))
		assert.True(t, strings.HasSuffix(got, "…"))
	})
}
