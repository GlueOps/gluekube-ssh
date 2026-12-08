package cmd

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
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
	a.rejectUnknownSubcommands(root)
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

// Ctrl-C while ssh or docker runs a command is an interrupt (130), not "ssh could not connect".
// The runner's code for a signalled child is 128+N, which used to be reported as a connect failure.
func TestInterruptDuringARemoteCommandExits130(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		fake func(e *env) *fakeSSH
	}{
		{"ssh", []string{"ssh", fqdn, "--profile", "p", "--", "sleep", "60"}, func(e *env) *fakeSSH { return e.ssh }},
		{"ssh json", []string{"ssh", fqdn, "--profile", "p", "-o", "json", "--", "sleep", "60"}, func(e *env) *fakeSSH { return e.ssh }},
		{"ansible", []string{"ansible", fqdn, "--profile", "p", "--", "sleep", "60"}, func(e *env) *fakeSSH { return e.docker }},
		{"ansible json", []string{"ansible", fqdn, "--profile", "p", "-o", "json", "--", "sleep", "60"}, func(e *env) *fakeSSH { return e.docker }},
		{"kubeconfig", []string{"kubeconfig", fqdn, "--profile", "p", "--kubeconfig", filepath.Join(t.TempDir(), "kc")}, func(e *env) *fakeSSH { return e.ssh }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.seed(e.good("p"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e.ctx = ctx
			// the only Run is the command itself: Ctrl-C arrives while it runs, and the child ends by signal
			tc.fake(e).onRun = func(sshRun) (int, string, string) {
				cancel()
				return 255, "partial output", ""
			}
			code, out, errs := e.runWait("", nil, tc.args...)
			if code != 130 {
				t.Fatalf("exit %d, want 130: %q %q", code, out, errs)
			}
			if strings.HasSuffix(tc.name, "json") {
				// a script still gets what the command had printed, and why it stopped
				res := mustJSON(t, out)
				if res["error"] != "interrupted" || res["stdout"] != "partial output" || res["cluster"] == nil {
					t.Fatalf("interrupted -o json answered %q, want the object with error \"interrupted\" and the partial stdout", out)
				}
			}
			if strings.Contains(errs+out, "could not connect") || strings.Contains(errs+out, "bastion reachable") {
				t.Fatalf("an interrupt is reported as a failed connection: %q %q", out, errs)
			}
		})
	}
}

// A typo in a group command is still answered in JSON when -o json was asked for: stdout used to be
// empty, so a script parsing it got nothing to parse.
func TestUnknownSubcommandAnswersInJSON(t *testing.T) {
	for _, args := range [][]string{{"cluster", "bogus", "-o", "json"}, {"run", "bogus", "-o", "json"}, {"-o", "json", "profile", "nope"}} {
		code, out, errs := run(t, nil, args...)
		res := mustJSON(t, out)
		if code != ExitUsage || res["error"] == nil || !strings.Contains(res["error"].(string), "unknown command") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
}
