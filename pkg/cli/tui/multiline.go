// pkg/cli/tui/multiline.go
//
// The multi-line constructor: a text question whose answer may span several
// lines and keeps its line breaks.
//
// Like NewSecret it lives here rather than in a wizard because whether it can
// be asked at all is a property of the DRIVER. Unlike NewSecret it cannot
// degrade: there is no line-oriented way to read "several lines" that knows
// where they end. See NewMultiline.
package tui

import (
	"errors"
	"fmt"
	"strings"

	"github.com/charmbracelet/huh"
)

// ErrMultilineUnsupported is returned when a multi-line question would have to
// be asked on a run whose driver reads one line at a time.
var ErrMultilineUnsupported = errors.New("a value of more than one line cannot be entered on this terminal")

// NewMultiline returns a question answered by typing or pasting a value that
// may span several lines. Interior line breaks are recorded exactly as entered.
//
// It is built on huh's own Text field, and what that field does depends
// entirely on the driver:
//
//   - Under the terminal driver it is a multi-row editor. A paste arrives as
//     one message and lands with its line breaks; enter submits, and the keys
//     that add a line are the ones huh's help line names.
//   - Under the line-oriented driver huh prompts for it through the same line
//     scanner as a one-line Input. It reads the FIRST line, reports success,
//     and leaves the rest of a piped value for the next field to eat.
//   - The fail-closed driver refuses it like any other unanswered question,
//     with ErrUnanswered.
//
// So this question REFUSES to be asked unless the run's driver has said it can
// read several lines (State.MultilineInput, which RunWith records from the
// driver itself). A flow that wants to offer it only where it works consults
// the same accessor and skips the screen; one that offers it anyway gets
// ErrMultilineUnsupported before anything is prompted or read, never a
// truncated answer. An answer already in State is never refused: how it would
// have been typed does not matter once it does not have to be.
//
// THE VALUE IS VISIBLE while it is entered. huh's Text has no echo mode, so
// there is no hidden variant of this question; a caller collecting a credential
// says so in its guidance, and supplies a NoteValue that keeps it out of the
// summary.
//
// What is removed from the ends: blank lines before the first line with
// anything on it, and all whitespace after the last. The first line's own
// indentation is kept, because in a value where indentation carries structure
// it belongs to the value. An answer that turns out to be a single line is
// trimmed on both sides, as a one-line question's is. Whether the recorded
// value should END in a newline is the caller's to decide; it is recorded
// without one.
//
// Three things the terminal's editor does to what it is given, none of which
// this constructor can change. A tab becomes four spaces. A carriage return
// becomes a line break, which is right for a paste — terminals deliver a
// pasted line break as one — and means a CR LF pair that reaches the editor
// intact becomes two. And it holds ten thousand lines; a longer paste is cut
// there.
func NewMultiline(o TextOpts) *Question {
	q := &Question{opts: o.QuestionOpts, trim: trimBlankEnds}
	q.field = func() huh.Field {
		return huh.NewText().
			Key(o.Key).
			Title(o.Title).
			Value(&q.value).
			// No limit on length. A limit here does not refuse a long value, it
			// stores the part of the paste that fit.
			CharLimit(0).
			// huh's external editor round-trips the value through a
			// world-readable file in the temp directory and discards every
			// error on the way back. Neither is acceptable for what this
			// question is used to collect.
			ExternalEditor(false).
			Validate(func(in string) error { return q.checkTyped(o, in) })
	}
	q.prepareValue = func(*State) {
		q.dflt = ""
		if o.Default != nil {
			q.dflt = q.trim(o.Default())
		}
		q.value = q.dflt
	}
	q.applyValue = func(st *State) error { return q.applyText(o, st) }
	q.unaskable = func(st *State) error {
		if st.MultilineInput() {
			return nil
		}
		if st.NonInteractive() {
			// The same refusal the fail-closed driver gives, given here rather
			// than left to it: what a caller matches on must not depend on
			// which driver a non-interactive run happened to be handed.
			return unanswered(o.ID)
		}
		label := o.Title
		if label == "" {
			label = o.Label
		}
		if label == "" {
			return ErrMultilineUnsupported
		}
		return fmt.Errorf("%s: %w", label, ErrMultilineUnsupported)
	}
	return q
}

// trimBlankEnds is what a multi-line answer loses at its ends; see
// NewMultiline for why it is not strings.TrimSpace.
func trimBlankEnds(v string) string {
	v = strings.TrimRight(v, " \t\r\n")
	for {
		i := strings.IndexByte(v, '\n')
		if i < 0 {
			return strings.TrimSpace(v)
		}
		if strings.TrimSpace(v[:i]) != "" {
			return v
		}
		v = v[i+1:]
	}
}
