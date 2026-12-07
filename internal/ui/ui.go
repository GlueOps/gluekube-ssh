// Package ui is how gluekube-ssh talks to the operator. Data (tables, JSON) goes to Out;
// status lines go to Err, so stdout stays pipeable. Colour is on only for a terminal, and
// never with --no-color or NO_COLOR.
package ui

import (
	"fmt"
	"io"
	"os"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"golang.org/x/term"
)

// Printer writes styled output.
type Printer struct {
	Out, Err io.Writer
	err      *lipgloss.Renderer
}

// IsTerminal reports whether w is a terminal.
func IsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// New builds a Printer. noColor forces plain output.
func New(out, err io.Writer, noColor bool) *Printer {
	if _, set := os.LookupEnv("NO_COLOR"); set {
		noColor = true
	}
	r := lipgloss.NewRenderer(err)
	if noColor || !IsTerminal(err) {
		r.SetColorProfile(termenv.Ascii)
	}
	return &Printer{Out: out, Err: err, err: r}
}

// Colours of the old gum menu, kept so the output reads the same.
const (
	colorPink   = "212"
	colorRed    = "196"
	colorOrange = "214"
	colorGrey   = "245"
	colorGreen  = "46"
)

func (p *Printer) line(color string, bold bool, format string, a ...any) {
	s := p.err.NewStyle().Foreground(lipgloss.Color(color)).Bold(bold)
	fmt.Fprintln(p.Err, s.Render(fmt.Sprintf(format, a...)))
}

// Info is a progress line.
func (p *Printer) Info(format string, a ...any) { p.line(colorPink, false, format, a...) }

// Note is a low-key line.
func (p *Printer) Note(format string, a ...any) { p.line(colorGrey, false, format, a...) }

// Success is a ✅ line.
func (p *Printer) Success(format string, a ...any) { p.line(colorGreen, false, "✅ "+format, a...) }

// Warn is an orange line.
func (p *Printer) Warn(format string, a ...any) { p.line(colorOrange, false, format, a...) }

// Error is a red ❌ line.
func (p *Printer) Error(format string, a ...any) { p.line(colorRed, false, "❌ "+format, a...) }

// Plain is an unstyled status line.
func (p *Printer) Plain(format string, a ...any) { fmt.Fprintf(p.Err, format+"\n", a...) }
