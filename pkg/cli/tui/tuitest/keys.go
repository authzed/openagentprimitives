// Package tuitest holds test doubles for pkg/cli/tui.
//
// Nearly every wizard test in this project drives its screens through
// tui.Plain, which needs no terminal. That driver is line-oriented, so it
// cannot exercise the one thing only the terminal driver does: take keys and
// pastes rather than lines. Keys is the driver for those tests.
package tuitest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
)

// settleTimeout bounds how long a submitted form is given to finish. It is a
// failure deadline, not a wait: a form that accepts its answer completes in
// microseconds, and one that refuses it is reported as soon as the commands it
// returned have run.
const settleTimeout = 10 * time.Second

// Keys is a tui.Driver that answers each presented group with scripted key
// messages, through a real huh form in its interactive mode — the mode the
// terminal driver runs, without the terminal.
//
// It implements tui.MultilineReader, because what it stands in for does.
//
// Answers holds one entry per PRESENTED screen, in order. A screen that is
// skipped, or answered ahead of time, is never presented and consumes none. A
// presentation the script does not cover, or one its keys leave unfinished, is
// an error naming the screen: on a terminal a refused answer leaves the user
// on the field, and here there is nobody to stay.
type Keys struct {
	Answers [][]tea.Msg

	// Presented records the ID of every screen presented, in order.
	Presented []string
}

// Type is the key message for typing s.
func Type(s string) tea.Msg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

// Paste is the key message a terminal with bracketed paste delivers for a
// pasted block: one message, line breaks included.
func Paste(s string) tea.Msg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s), Paste: true} }

// Enter, Down and Up are the keys a script navigates and submits with.
func Enter() tea.Msg { return tea.KeyMsg{Type: tea.KeyEnter} }
func Down() tea.Msg  { return tea.KeyMsg{Type: tea.KeyDown} }
func Up() tea.Msg    { return tea.KeyMsg{Type: tea.KeyUp} }

// ReadsMultiline implements tui.MultilineReader.
func (k *Keys) ReadsMultiline() bool { return true }

// Present implements tui.Driver.
func (k *Keys) Present(_ context.Context, screenID string, g *huh.Group) error {
	n := len(k.Presented)
	k.Presented = append(k.Presented, screenID)
	if n >= len(k.Answers) {
		return fmt.Errorf("tuitest: screen %q was presented, and the script has no answer for it", screenID)
	}

	form := huh.NewForm(g).WithWidth(80)
	// The commands Init and ordinary keys return are cursor blinks and focus
	// changes. Only a submission's commands carry the form forward, so only
	// those are run.
	_ = form.Init()
	for _, msg := range k.Answers[n] {
		_, cmd := form.Update(msg)
		if key, ok := msg.(tea.KeyMsg); ok && key.Type == tea.KeyEnter {
			if err := settle(form, cmd); err != nil {
				return fmt.Errorf("tuitest: screen %q: %w", screenID, err)
			}
		}
	}

	switch form.State {
	case huh.StateCompleted:
		return nil
	case huh.StateAborted:
		return fmt.Errorf("tuitest: screen %q canceled: %w", screenID, huh.ErrUserAborted)
	default:
		if errs := form.Errors(); len(errs) > 0 {
			return fmt.Errorf("tuitest: screen %q refused its answer: %w", screenID, errors.Join(errs...))
		}
		return fmt.Errorf("tuitest: screen %q was not answered by its script", screenID)
	}
}

// settle runs cmd and every command it leads to, feeding each message back to
// the form, until the form leaves its normal state or nothing is left to run.
//
// Commands run concurrently because some of them are timers (a cursor blink
// waits half a second before it reports), and the one that matters must not
// queue behind them. A blink's own message is dropped rather than fed back:
// answering it schedules the next one, forever.
func settle(form *huh.Form, cmd tea.Cmd) error {
	results := make(chan tea.Msg)
	done := make(chan struct{})
	defer close(done)

	pending := 0
	launch := func(c tea.Cmd) {
		if c == nil {
			return
		}
		pending++
		go func() {
			select {
			case results <- c():
			case <-done:
			}
		}()
	}
	launch(cmd)

	deadline := time.After(settleTimeout)
	for pending > 0 && form.State == huh.StateNormal {
		select {
		case msg := <-results:
			pending--
			if cmds, ok := asCmds(msg); ok {
				for _, c := range cmds {
					launch(c)
				}
				continue
			}
			if msg == nil || isBlink(msg) {
				continue
			}
			_, next := form.Update(msg)
			launch(next)
		case <-deadline:
			return errors.New("the form did not settle")
		}
	}
	return nil
}

// asCmds unpacks a message that is itself a list of commands — bubbletea's
// batch and its unexported sequence, which have the same shape.
func asCmds(msg tea.Msg) ([]tea.Cmd, bool) {
	if msg == nil {
		return nil, false
	}
	v := reflect.ValueOf(msg)
	if v.Kind() != reflect.Slice || v.Type().Elem() != reflect.TypeOf(tea.Cmd(nil)) {
		return nil, false
	}
	out := make([]tea.Cmd, v.Len())
	for i := range out {
		out[i], _ = v.Index(i).Interface().(tea.Cmd)
	}
	return out, true
}

// isBlink reports whether msg is one of the cursor's own timer messages, by the
// package that declares it: several of them are unexported.
func isBlink(msg tea.Msg) bool {
	return reflect.TypeOf(msg).PkgPath() == "github.com/charmbracelet/bubbles/cursor"
}
