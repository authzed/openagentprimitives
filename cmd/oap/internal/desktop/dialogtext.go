package desktop

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// FlattenDialogText makes untrusted text (a bundle's name or description, a
// registry or install error) safe to show as one line of a native dialog or
// notification: every non-printable rune becomes a space, runs of spaces
// collapse to one, and the result is capped at maxRunes runes with a
// trailing ellipsis.
//
// Non-printable covers more than control characters: format runes such as
// U+202E RIGHT-TO-LEFT OVERRIDE and U+200B ZERO WIDTH SPACE could visually
// reorder or hide text, and a newline could forge a line of a dialog that
// mixes this text with the app's own. unicode.IsPrint is the same set Go's
// %q leaves unescaped.
//
// It is the one sanitizer for every dialog the desktop app shows, so a rule
// added here reaches them all.
func FlattenDialogText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "…"
}
