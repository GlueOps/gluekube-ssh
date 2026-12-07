package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/spf13/cobra"
)

// Usage errors are exit 2 for every command, never 1, and write nothing on stdout.
func TestUsageErrorsExit2(t *testing.T) {
	for _, args := range [][]string{
		{"bogus"},
		{"version", "--bogus"},
		{"version", "extra"},
		{"version", "-o", "yaml"},
		{"--output", "yaml", "version"},
	} {
		if code, out, errs := run(t, nil, args...); code != ExitUsage || out != "" || errs == "" {
			t.Errorf("%v: exit %d out %q err %q, want exit 2", args, code, out, errs)
		}
	}
}

// A group command (only subcommands) with an unknown subcommand is a usage error, not help
// and exit 0: a script calling a subcommand that does not exist must not silently do nothing.
func TestUnknownSubcommandOfAGroupExits2(t *testing.T) {
	var out, errb bytes.Buffer
	a := NewApp("v0", "c", &out, &errb)
	root := a.Root()
	grp := &cobra.Command{Use: "grp"}
	grp.AddCommand(&cobra.Command{Use: "known", RunE: func(*cobra.Command, []string) error { return nil }})
	root.AddCommand(grp)
	rejectUnknownSubcommands(root)
	a.markRunning(root)
	root.SetArgs([]string{"grp", "nope"})
	err := root.ExecuteContext(context.Background())
	var ee *ExitError
	if !asExit(err, &ee) || ee.Code != ExitUsage {
		t.Fatalf("err %v, want an ExitError with code %d", err, ExitUsage)
	}
}

func asExit(err error, target **ExitError) bool {
	for err != nil {
		if e, ok := err.(*ExitError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
