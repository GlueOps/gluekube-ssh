package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/huh"
	"golang.org/x/term"
)

// ErrNoTerminal is returned by a prompt that has no terminal to ask on.
var ErrNoTerminal = errors.New("no terminal to ask on")

// ErrInterrupted is returned by a prompt the operator leaves with Ctrl-C while the terminal is
// in raw mode (no signal cancels the command's context then). The CLI maps it to exit 130,
// like a cancelled context.
var ErrInterrupted = errors.New("interrupted")

// ErrUsage marks a command line the flows cannot act on. The CLI exits 2 for it, like any
// other usage error.
var ErrUsage = errors.New("usage error")

type usageError struct{ err error }

func (u usageError) Error() string        { return u.err.Error() }
func (u usageError) Unwrap() error        { return u.err }
func (u usageError) Is(target error) bool { return target == ErrUsage }

// Usage marks err as a usage error (errors.Is(err, ErrUsage)) without changing its text.
func Usage(err error) error { return usageError{err} }

// ErrDeclined is returned by a flow whose confirmation was answered no. The CLI exits 3 for
// it, so "applied" and "skipped" differ for a script.
var ErrDeclined = errors.New("declined")

// Back is what Choose returns when the operator backs out (Esc or Ctrl-C), and the option the
// menus offer for it.
const Back = "◀ Back"

// Prompter asks the operator. Every method backs out cleanly: Esc or Ctrl-C in Choose returns
// Back, in Confirm false, in Input and Password "".
type Prompter interface {
	Confirm(title string) (bool, error)
	// Password asks for a secret without echoing it. Esc or Ctrl-C returns "".
	Password(title string) (string, error)
	// Choose shows a list; the answer is one of options (or Back).
	Choose(title string, options ...string) (string, error)
	// Input asks for one line of text.
	Input(title, placeholder string) (string, error)
	// Pause holds the screen until the operator presses Enter, so output is read before a menu redraws.
	Pause(title string) error
	Interactive() bool
}

// TTY prompts on the terminal (huh forms).
type TTY struct {
	In  *os.File
	Out io.Writer
}

// NewTTY returns a terminal prompter on stdin/stderr.
func NewTTY() *TTY { return &TTY{In: os.Stdin, Out: os.Stderr} }

// Interactive reports whether stdin is a terminal.
func (t *TTY) Interactive() bool { return term.IsTerminal(int(t.In.Fd())) }

// input is what a form reads its keys from. Each form is its own bubbletea program, and a program
// leaves its input reader registered (epoll) on the open file description it read: every form that
// shares stdin's leaves another behind, and from the third form on one of them sometimes wakes first
// and swallows a keystroke meant for the form on screen (about 1 key in 12, measured). A terminal
// opened afresh for this form, and closed with it, has no such leftovers: closing the last
// descriptor releases the description and its registrations.
func (t *TTY) input() (in *os.File, release func()) {
	if t.In == os.Stdin {
		if f, err := os.Open("/dev/tty"); err == nil {
			return f, func() { _ = f.Close() }
		}
	}
	return t.In, func() {}
}

func (t *TTY) run(f huh.Field) error {
	if !t.Interactive() {
		return ErrNoTerminal
	}
	in, release := t.input()
	defer release()
	form := newForm(f).WithInput(in).WithOutput(t.Out).WithShowHelp(false)
	err := form.Run()
	// A SIGTERM ends the form through bubbletea's quit message with no error and no answer:
	// that is not an answer, so report it as backed out.
	if err == nil && form.State != huh.StateCompleted {
		return huh.ErrUserAborted
	}
	return err
}

// newForm is a one-field form where Esc backs out as well as Ctrl-C.
func newForm(f huh.Field) *huh.Form {
	km := huh.NewDefaultKeyMap()
	km.Quit = key.NewBinding(key.WithKeys("ctrl+c", "esc"))
	return huh.NewForm(huh.NewGroup(f)).WithKeyMap(km)
}

// Confirm asks yes/no; No is the default.
func (t *TTY) Confirm(title string) (bool, error) {
	var v bool
	err := t.run(huh.NewConfirm().Title(title).Affirmative("Yes").Negative("No").Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return false, nil
	}
	return v, err
}

// Password asks for a secret; what is typed is not shown.
func (t *TTY) Password(title string) (string, error) {
	var v string
	err := t.run(huh.NewInput().Title(title).EchoMode(huh.EchoModePassword).Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return "", nil
	}
	return strings.TrimSpace(v), err
}

// Choose shows a selection list.
func (t *TTY) Choose(title string, options ...string) (string, error) {
	var v string
	opts := make([]huh.Option[string], len(options))
	for i, o := range options {
		opts[i] = huh.NewOption(o, o)
	}
	err := t.run(huh.NewSelect[string]().Title(title).Options(opts...).Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return Back, nil
	}
	return v, err
}

// Input asks for one line.
func (t *TTY) Input(title, placeholder string) (string, error) {
	var v string
	err := t.run(huh.NewInput().Title(title).Placeholder(placeholder).Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return "", nil
	}
	return strings.TrimSpace(v), err
}

// Pause waits for Enter.
func (t *TTY) Pause(title string) error {
	err := t.run(huh.NewNote().Title(title).Next(true).NextLabel("Continue"))
	if errors.Is(err, huh.ErrUserAborted) {
		return nil
	}
	return err
}

// Script is a Prompter for tests: it answers from a queue and records each question.
type Script struct {
	Answers []string // Confirm: "yes"/"no"; Password, Input: the text; Choose: one of the options
	Asked   []string // every question, as "KIND title"; a Pause is recorded and needs no answer
}

func (s *Script) next(kind, title string) (string, error) {
	s.Asked = append(s.Asked, kind+" "+title)
	if len(s.Answers) == 0 {
		return "", fmt.Errorf("script: no answer for %s %q", kind, title)
	}
	a := s.Answers[0]
	s.Answers = s.Answers[1:]
	return a, nil
}

// Choose answers from the script; the answer must be one of the options.
func (s *Script) Choose(title string, options ...string) (string, error) {
	a, err := s.next("CHOOSE", title)
	if err != nil {
		return "", err
	}
	if a == Back { // Esc: a terminal returns it whatever the options are
		return a, nil
	}
	for _, o := range options {
		if o == a {
			return a, nil
		}
	}
	return "", fmt.Errorf("script: %q is not an option of %q (%v)", a, title, options)
}

// Input answers from the script.
func (s *Script) Input(title, _ string) (string, error) { return s.next("INPUT", title) }

// Pause records that the screen was held.
func (s *Script) Pause(title string) error {
	s.Asked = append(s.Asked, "PAUSE "+title)
	return nil
}

// Confirm answers from the script.
func (s *Script) Confirm(title string) (bool, error) {
	s.Asked = append(s.Asked, "CONFIRM "+title)
	if len(s.Answers) == 0 {
		return false, fmt.Errorf("script: no answer for %q", title)
	}
	a := s.Answers[0]
	s.Answers = s.Answers[1:]
	return strings.EqualFold(a, "yes"), nil
}

// Password answers from the script.
func (s *Script) Password(title string) (string, error) {
	s.Asked = append(s.Asked, "PASSWORD "+title)
	if len(s.Answers) == 0 {
		return "", fmt.Errorf("script: no answer for %q", title)
	}
	a := s.Answers[0]
	s.Answers = s.Answers[1:]
	return a, nil
}

// Interactive is always true for a script.
func (s *Script) Interactive() bool { return true }
