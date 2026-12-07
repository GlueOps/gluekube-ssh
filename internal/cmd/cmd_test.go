package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/ui"
)

// noTerminal is a Prompter with no terminal behind it: a script or an agent.
type noTerminal struct{}

func (noTerminal) Confirm(string) (bool, error)             { return false, ui.ErrNoTerminal }
func (noTerminal) Password(string) (string, error)          { return "", ui.ErrNoTerminal }
func (noTerminal) Choose(string, ...string) (string, error) { return "", ui.ErrNoTerminal }
func (noTerminal) Input(string, string) (string, error)     { return "", ui.ErrNoTerminal }
func (noTerminal) Pause(string) error                       { return ui.ErrNoTerminal }
func (noTerminal) Interactive() bool                        { return false }

// runWith runs the CLI with args after setup has adjusted the App, and returns the exit code,
// stdout and stderr. Without a setup the prompter is "no terminal".
func runWith(t *testing.T, setup func(*App), args ...string) (int, string, string) {
	t.Helper()
	return runWithCtx(t, context.Background(), setup, args...)
}

// runWithCtx runs the command under ctx: a test cancels it the way Ctrl-C cancels Main's context.
func runWithCtx(t *testing.T, ctx context.Context, setup func(*App), args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	a := NewApp("v0.0.0-test", "abc123", &out, &errb)
	a.Prompt = noTerminal{}
	if setup != nil {
		setup(a)
	}
	code := a.Execute(ctx, args)
	return code, out.String(), errb.String()
}

func run(t *testing.T, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
	return runWith(t, nil, args...)
}

// dangerCmd is a stand-in for any command that changes something: it goes through the one
// confirm path and reports whether it ran.
func dangerCmd(a *App, ran *bool) *cobra.Command {
	return &cobra.Command{
		Use:  "danger",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := a.confirm("Do the dangerous thing?"); err != nil {
				return err
			}
			*ran = true
			return nil
		},
	}
}

// runDanger runs "danger" (registered next to the real commands) with the given prompter.
func runDanger(t *testing.T, pr ui.Prompter, args ...string) (code int, ran bool, msg string) {
	t.Helper()
	var out, errb bytes.Buffer
	a := NewApp("v0.0.0-test", "abc123", &out, &errb)
	a.Prompt = pr
	root := a.Root()
	d := dangerCmd(a, &ran)
	root.AddCommand(d)
	a.markRunning(d)
	root.SetArgs(append([]string{"danger"}, args...))
	err := root.ExecuteContext(context.Background())
	if err != nil {
		msg = err.Error()
	}
	switch {
	case err == nil:
		code = 0
	case errors.Is(err, ui.ErrDeclined):
		code = ExitDeclined
	case errors.Is(err, ui.ErrUsage):
		code = ExitUsage
	default:
		code = 1
	}
	return code, ran, msg
}
