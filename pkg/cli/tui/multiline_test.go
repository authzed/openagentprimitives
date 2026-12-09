package tui_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/cli/tui"
	"github.com/authzed/openagentprimitives/pkg/cli/tui/tuitest"
)

const keyBlock = "block"

// newBlockQuestion is the multi-line question every test here asks.
func newBlockQuestion() *tui.Question {
	return tui.NewMultiline(tui.TextOpts{
		QuestionOpts: tui.QuestionOpts{ID: "block", Label: "Block", Key: keyBlock, Title: "Paste the block"},
	})
}

// pasted is the script for one presentation: a paste, then enter.
func pasted(s string) [][]tea.Msg {
	return [][]tea.Msg{{tuitest.Paste(s), tuitest.Enter()}}
}

// TestNewMultiline_UnderEachDriver is the reason the question refuses to be
// asked where it cannot be answered faithfully.
//
// huh's Text field is a multi-row editor only inside a bubbletea program. Run
// accessibly it prompts through the same line scanner as a one-line Input, so
// it would take the first line of a piped value, report success, and leave the
// rest for the next field. The line-oriented case below asserts on the READER
// as well as the State: a refusal that had already consumed a line would have
// moved the damage rather than prevented it.
func TestNewMultiline_UnderEachDriver(t *testing.T) {
	const piped = "line one\nline two\nline three\n"

	t.Run("keys and pastes (the terminal driver's mode): recorded with its line breaks", func(t *testing.T) {
		driver := &tuitest.Keys{Answers: pasted(piped)}
		st, err := tui.Run(context.Background(), []tui.Screen{newBlockQuestion()},
			tui.Options{Theme: tui.NewTheme(tui.Caps{}), Driver: driver})
		require.NoError(t, err)
		assert.True(t, st.MultilineInput())
		assert.Equal(t, "line one\nline two\nline three", st.Get(keyBlock))
	})

	t.Run("line-oriented driver, piped multi-line value: refused before a byte is read, nothing recorded", func(t *testing.T) {
		in := strings.NewReader(piped)
		var out bytes.Buffer
		st, err := tui.Run(context.Background(), []tui.Screen{newBlockQuestion()},
			tui.Options{Theme: tui.NewTheme(tui.Caps{}), In: in, Out: &out})
		require.ErrorIs(t, err, tui.ErrMultilineUnsupported)
		assert.False(t, st.MultilineInput())
		assert.False(t, st.Has(keyBlock), "a first line must not be recorded as the value")
		assert.Empty(t, out.String(), "nothing may be prompted for")

		rest, rerr := io.ReadAll(in)
		require.NoError(t, rerr)
		assert.Equal(t, piped, string(rest), "the input must be left for whoever reads next")
	})

	t.Run("fail-closed driver: refused as unanswered, nothing recorded", func(t *testing.T) {
		st, err := tui.Run(context.Background(), []tui.Screen{newBlockQuestion()},
			tui.Options{Theme: tui.NewTheme(tui.Caps{}), NonInteractive: true})
		require.ErrorIs(t, err, tui.ErrUnanswered)
		assert.False(t, st.Has(keyBlock))
	})

	t.Run("answered ahead of time: recorded under a line-oriented driver, and not asked", func(t *testing.T) {
		st := tui.NewState()
		st.Set(keyBlock, "\nline one\nline two\n\n")
		var out bytes.Buffer
		got, err := tui.RunWith(context.Background(), []tui.Screen{newBlockQuestion()},
			tui.Options{Theme: tui.NewTheme(tui.Caps{}), In: strings.NewReader(""), Out: &out}, st)
		require.NoError(t, err)
		assert.Equal(t, "line one\nline two", got.Get(keyBlock))
		assert.Empty(t, out.String())
	})
}

// TestNewMultiline_KeepsEverythingButTheEnds pins what is and is not removed.
// Each value goes through the field itself, as a paste, so the cases also cover
// what the editor does on the way in.
func TestNewMultiline_KeepsEverythingButTheEnds(t *testing.T) {
	longLine := strings.Repeat("k", 2000)
	manyLines := strings.TrimSuffix(strings.Repeat("row\n", 150), "\n")

	cases := []struct {
		name  string
		paste string
		want  string
	}{
		{
			name:  "interior line breaks and blank lines: kept exactly",
			paste: "one\n\ntwo\nthree",
			want:  "one\n\ntwo\nthree",
		},
		{
			name:  "blank lines before and whitespace after: removed",
			paste: "\n  \none\ntwo  \n\n\n",
			want:  "one\ntwo",
		},
		{
			name:  "the first line's indentation: kept, it belongs to the value",
			paste: "  key:\n    nested: 1\n",
			want:  "  key:\n    nested: 1",
		},
		{
			name:  "a value that is one line after all: trimmed on both sides",
			paste: "  just one line  \n",
			want:  "just one line",
		},
		{
			name:  "a line far wider than the field: kept whole",
			paste: "head\n" + longLine + "\ntail",
			want:  "head\n" + longLine + "\ntail",
		},
		{
			name:  "more lines than the field shows: all kept",
			paste: manyLines,
			want:  manyLines,
		},
		{
			name:  "carriage returns, as a terminal delivers a pasted line break: line breaks",
			paste: "one\rtwo\rthree",
			want:  "one\ntwo\nthree",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := tui.Run(context.Background(), []tui.Screen{newBlockQuestion()},
				tui.Options{Theme: tui.NewTheme(tui.Caps{}), Driver: &tuitest.Keys{Answers: pasted(tc.paste)}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, st.Get(keyBlock))
		})
	}
}

// TestNewMultiline_RefusesAnEmptyAnswer: an editor submitted with nothing in
// it, or with only blank lines, is not an answer.
func TestNewMultiline_RefusesAnEmptyAnswer(t *testing.T) {
	cases := []struct {
		name string
		keys []tea.Msg
	}{
		{name: "submitted untouched: refused, nothing recorded", keys: []tea.Msg{tuitest.Enter()}},
		{name: "only blank lines: refused, nothing recorded", keys: []tea.Msg{tuitest.Paste("\n  \n\n"), tuitest.Enter()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := tui.Run(context.Background(), []tui.Screen{newBlockQuestion()},
				tui.Options{Theme: tui.NewTheme(tui.Caps{}), Driver: &tuitest.Keys{Answers: [][]tea.Msg{tc.keys}}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "nothing was supplied")
			assert.False(t, st.Has(keyBlock))
		})
	}
}

// TestRunRecordsWhetherItsDriverReadsMultiline: the fact comes from the driver
// that presents, and a value seeded under its key cannot stand in for it.
func TestRunRecordsWhetherItsDriverReadsMultiline(t *testing.T) {
	seeded := tui.NewState()
	seeded.SetBool(tui.KeyMultilineInput, true)

	st, err := tui.RunWith(context.Background(), nil,
		tui.Options{Theme: tui.NewTheme(tui.Caps{}), In: strings.NewReader(""), Out: io.Discard}, seeded)
	require.NoError(t, err)
	assert.False(t, st.MultilineInput(), "a line-oriented run must not be talked into a multi-line question")

	st, err = tui.Run(context.Background(), nil,
		tui.Options{Theme: tui.NewTheme(tui.Caps{}), Driver: &tuitest.Keys{}})
	require.NoError(t, err)
	assert.True(t, st.MultilineInput())
}
