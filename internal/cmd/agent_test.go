package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/glueops/gluekube-ssh/internal/ui"
)

// version -o json is one JSON object on stdout and nothing else.
func TestVersionJSON(t *testing.T) {
	code, out, _ := run(t, nil, "version", "-o", "json")
	var res map[string]string
	if err := json.Unmarshal([]byte(out), &res); err != nil || code != 0 || res["version"] != "v0.0.0-test" || res["commit"] != "abc123" {
		t.Fatalf("exit %d %v %q", code, err, out)
	}
	if code, out, _ := run(t, nil, "version"); code != 0 || out != "gluekube-ssh v0.0.0-test (abc123)\n" {
		t.Fatalf("text form: exit %d %q", code, out)
	}
}

// A command line cobra rejects still answers in JSON when JSON was asked for.
func TestUsageErrorJSON(t *testing.T) {
	code, out, _ := run(t, nil, "version", "--bogus", "-o", "json")
	var res map[string]string
	if err := json.Unmarshal([]byte(out), &res); err != nil || code != ExitUsage || !strings.Contains(res["error"], "bogus") {
		t.Fatalf("exit %d %v %q", code, err, out)
	}
	// no JSON requested: stdout stays empty
	if code, out, _ = run(t, nil, "version", "--bogus"); code != ExitUsage || out != "" {
		t.Fatalf("exit %d %q", code, out)
	}
}

func TestWantsJSON(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"-o", "json"}, true},
		{[]string{"--output", "json"}, true},
		{[]string{"--output=json"}, true},
		{[]string{"-ojson"}, true},
		{[]string{"-yo", "json"}, true},
		{[]string{"-o", "text"}, false},
		{[]string{"ssh", "host", "--", "-o", "json"}, false},
		{nil, false},
	} {
		if got := wantsJSON(tc.args); got != tc.want {
			t.Errorf("wantsJSON(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// Only the explicit --yes approves: an exported variable outlives the command it was set for.
func TestApprovalEnvironmentVariablesDoNotApprove(t *testing.T) {
	t.Setenv("GLUEKUBE_SSH_YES", "true")
	t.Setenv("GLUEKUBE_SSH_ASSUME_YES", "1")
	t.Setenv("YES", "1")

	// at a terminal it still asks (the scripted "no" is the answer) ...
	pr := &ui.Script{Answers: []string{"no"}}
	code, ran, msg := runDanger(t, pr)
	if code != ExitDeclined || ran || len(pr.Asked) != 1 {
		t.Fatalf("at a terminal: exit %d ran %v asked %v %q", code, ran, pr.Asked, msg)
	}
	// ... and without one it refuses
	code, ran, msg = runDanger(t, noTerminal{})
	if code != ExitUsage || ran || !strings.Contains(msg, "pass --yes") {
		t.Fatalf("without a terminal: exit %d ran %v %q", code, ran, msg)
	}
	// the flag still works, with or without a terminal
	for _, flag := range []string{"--yes", "-y"} {
		if code, ran, _ := runDanger(t, noTerminal{}, flag); code != 0 || !ran {
			t.Fatalf("%s: exit %d ran %v", flag, code, ran)
		}
	}
}

// A confirm that is answered yes at a terminal runs the command.
func TestConfirmYesAtATerminalRuns(t *testing.T) {
	pr := &ui.Script{Answers: []string{"yes"}}
	if code, ran, _ := runDanger(t, pr); code != 0 || !ran {
		t.Fatalf("exit %d ran %v", code, ran)
	}
}

// JSON is not HTML-escaped: output and errors with < > & stay readable (and still parse).
func TestJSONIsNotHTMLEscaped(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.ssh.onRun = func(sshRun) (int, string, string) { return 0, "<tag> & 'quoted'\n", "" }
	code, out, _ := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "echo")
	if code != 0 || !strings.Contains(out, `"<tag> & 'quoted'\n"`) || strings.Contains(out, "\\u00"+"3c") {
		t.Fatalf("exit %d %q", code, out)
	}
	if mustJSON(t, out)["stdout"] != "<tag> & 'quoted'\n" {
		t.Fatalf("%q", out)
	}
}
