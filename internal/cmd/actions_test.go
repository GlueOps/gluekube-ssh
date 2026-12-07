package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/glueops/gluekube-ssh/internal/ui"
)

func jsonList(t *testing.T, m map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := m[key].([]any)
	if !ok {
		t.Fatalf("%q is not a list in %v", key, m)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, x := range raw {
		out = append(out, x.(map[string]any))
	}
	return out
}

// ---- action list -----------------------------------------------------------------------------

func TestActionList(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))

	// with a cluster: its org
	code, out, errs := e.runIn("", nil, "action", "list", fqdn, "--profile", "p", "-o", "json")
	res := mustJSON(t, out)
	acts := jsonList(t, res, "actions")
	if code != 0 || res["org"] != "foobar.example" || len(acts) != 6 || acts[0]["id"] != "act-up" || acts[0]["label"] != "Upgrade Kubernetes" ||
		acts[0]["description"] != "Upgrade the cluster" || acts[1]["description"] != "" {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if got := e.data.actionOrgs; len(got) != 1 || got[0] != "o2" {
		t.Fatalf("actions are read in the cluster's org: %v", got)
	}
	// without one: --org
	code, out, _ = e.runIn("", nil, "action", "list", "--profile", "p", "--org", "foobar.example", "-o", "json")
	if code != 0 || mustJSON(t, out)["org"] != "foobar.example" || e.data.actionOrgs[1] != "o2" {
		t.Fatalf("exit %d %q", code, out)
	}
	// several orgs and no --org: not guessed
	code, out, errs = e.runIn("", nil, "action", "list", "--profile", "p", "-o", "json")
	if code != ExitUsage || !strings.Contains(errs, "other.example, foobar.example, locked.example") || mustJSON(t, out)["error"] == nil || len(e.data.actionOrgs) != 2 {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	// text
	code, out, _ = e.runIn("", nil, "action", "list", fqdn, "--profile", "p")
	if code != 0 || !strings.HasPrefix(out, "ACTION") || !strings.Contains(out, "Upgrade Kubernetes") || !strings.Contains(out, "act-reboot") {
		t.Fatalf("text: exit %d %q", code, out)
	}

	// the only org there is needs no --org
	d := defaultData("", "")
	d.orgs = `[{"id":"o2","name":"foobar.example"}]`
	one := newEnvData(t, d)
	one.seed(one.good("p"))
	if code, out, _ := one.runIn("", nil, "action", "list", "--profile", "p", "-o", "json"); code != 0 || mustJSON(t, out)["org"] != "foobar.example" {
		t.Fatalf("single org: exit %d %q", code, out)
	}
}

func TestActionListAPIErrorIsExit1(t *testing.T) {
	d := defaultData("", "")
	d.actions = `{"message":"x"}` // not a list
	e := newEnvData(t, d)
	e.seed(e.good("p"))
	if code, out, _ := e.runIn("", nil, "action", "list", fqdn, "--profile", "p", "-o", "json"); code != 1 || mustJSON(t, out)["error"] == nil {
		t.Fatalf("exit %d %q", code, out)
	}
}

// ---- action run ------------------------------------------------------------------------------

func TestActionRunAsksFirst(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	args := []string{"action", "run", fqdn, "Upgrade Kubernetes", "--profile", "p", "-o", "json"}

	// no terminal: refused with the way out, nothing POSTed
	code, out, errs := e.runIn("", nil, args...)
	if code != ExitUsage || !strings.Contains(errs, "--yes") || len(e.data.posts) != 0 || mustJSON(t, out)["error"] == nil {
		t.Fatalf("no terminal: exit %d %q %q", code, out, errs)
	}
	// the environment does not approve
	t.Setenv("GLUEKUBE_SSH_YES", "1")
	if code, _, _ := e.runIn("", nil, args...); code != ExitUsage || len(e.data.posts) != 0 {
		t.Fatalf("env: exit %d", code)
	}
	// declined
	pr := &ui.Script{Answers: []string{"no"}}
	if code, _, _ := e.runIn("", pr, args...); code != ExitDeclined || len(e.data.posts) != 0 {
		t.Fatalf("declined: exit %d", code)
	}
	if len(pr.Asked) != 1 || pr.Asked[0] != `CONFIRM Run action "Upgrade Kubernetes" on cluster nonprod.foobar.example?` {
		t.Fatalf("asked %q", pr.Asked)
	}
	// yes at a terminal
	pr = &ui.Script{Answers: []string{"yes"}}
	code, out, errs = e.runIn("", pr, args...)
	res := mustJSON(t, out)
	run, _ := res["run"].(map[string]any)
	act, _ := res["action"].(map[string]any)
	if code != 0 || res["cluster"] != fqdn || res["org"] != "foobar.example" || act["id"] != "act-up" || act["label"] != "Upgrade Kubernetes" ||
		run["id"] != "run-1" || run["status"] != "queued" || res["error"] != "" {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if got := strings.Join(e.data.posts, "|"); got != "POST /clusters/c2/actions/act-up/runs org=o2" {
		t.Fatalf("posts %s", got)
	}
	// --yes without a terminal, and in text form
	code, out, errs = e.runIn("", nil, "action", "run", fqdn, "act-reboot", "--profile", "p", "--yes")
	if code != 0 || out != "" || !strings.Contains(errs, "Cluster run created: run-2 (queued)") || !strings.Contains(errs, "run show "+fqdn+" run-2 --wait") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if n := len(e.data.posts); n != 2 || e.data.posts[1] != "POST /clusters/c2/actions/act-reboot/runs org=o2" {
		t.Fatalf("posts %v", e.data.posts)
	}
	// the actions are read in the cluster's org every time, or the API may not show them
	if len(e.data.actionOrgs) < 2 {
		t.Fatalf("actions were not read: %v", e.data.actionOrgs)
	}
	for _, org := range e.data.actionOrgs {
		if org != "o2" {
			t.Fatalf("an /admin/actions call without the cluster's org: %v", e.data.actionOrgs)
		}
	}
}

func TestActionRunFindsTheAction(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	run := func(action string) (int, string, string) {
		return e.runIn("", nil, "action", "run", fqdn, action, "--profile", "p", "--yes", "-o", "json")
	}
	for _, want := range []string{"act-up", "Upgrade Kubernetes", "upgrade kubernetes", "UPGRADE KUBERNETES"} {
		e.data.posts = nil
		if code, out, errs := run(want); code != 0 || len(e.data.posts) != 1 || !strings.Contains(e.data.posts[0], "/actions/act-up/runs") {
			t.Errorf("%q: exit %d %q %q posts %v", want, code, out, errs, e.data.posts)
		}
	}
	e.data.posts = nil
	// two actions with one label: use the id; nothing is run
	if code, out, errs := run("Dup"); code != 1 || !strings.Contains(errs, "act-dup1, act-dup2") || len(e.data.posts) != 0 || mustJSON(t, out)["error"] == nil {
		t.Fatalf("ambiguous: exit %d %q %q", code, out, errs)
	}
	if code, _, _ := run("act-dup2"); code == 0 && len(e.data.posts) != 1 {
		t.Fatalf("by id")
	}
	// unknown: what there is
	e.data.posts = nil
	if code, _, errs := run("Delete everything"); code != 1 || !strings.Contains(errs, `no action "Delete everything"`) || !strings.Contains(errs, "Upgrade Kubernetes (act-up)") || len(e.data.posts) != 0 {
		t.Fatalf("unknown: exit %d %q", code, errs)
	}
	if code, _, _ := e.runIn("", nil, "action", "run", fqdn, "  ", "--profile", "p", "--yes"); code != ExitUsage {
		t.Fatalf("empty action: exit %d", code)
	}
	for _, args := range [][]string{{"action", "run"}, {"action", "run", fqdn}, {"action", "run", fqdn, "a", "b"}, {"action", "run", fqdn, "a", "--timeout", "-1s"}} {
		if code, _, _ := e.runIn("", nil, append(args, "--profile", "p", "--yes")...); code != ExitUsage {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// What the API says when it refuses is what the caller reads.
func TestActionRunAPIRefusals(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	code, out, errs := e.runIn("", nil, "action", "run", fqdn, "Busy", "--profile", "p", "--yes", "-o", "json")
	if msg, _ := mustJSON(t, out)["error"].(string); code != 1 || !strings.Contains(msg, "HTTP 409") || !strings.Contains(msg, "a run is already in progress") || !strings.Contains(errs, "already in progress") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	code, out, _ = e.runIn("", nil, "action", "run", fqdn, "NoId", "--profile", "p", "--yes", "-o", "json")
	if msg, _ := mustJSON(t, out)["error"].(string); code != 1 || !strings.Contains(msg, "no run id") || !strings.Contains(msg, "quota exceeded") {
		t.Fatalf("exit %d %q", code, out)
	}
}

// ---- --wait ----------------------------------------------------------------------------------

func TestActionRunWait(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	args := []string{"action", "run", fqdn, "Upgrade Kubernetes", "--profile", "p", "--yes", "--wait", "-o", "json"}

	// queued -> running -> succeeded: exit 0, the final run, and a look per status
	e.data.runBodies["run-1"] = []string{runBody("run-1", "running"), runBody("run-1", "succeeded")}
	code, out, errs := e.runWait("", nil, args...)
	res := mustJSON(t, out)
	if run, _ := res["run"].(map[string]any); code != 0 || run["status"] != "succeeded" || res["error"] != "" || e.data.runGets["run-1"] != 2 {
		t.Fatalf("succeeded: exit %d %q gets %d", code, out, e.data.runGets["run-1"])
	}
	if !strings.Contains(errs, "Run run-1: queued") || !strings.Contains(errs, "Run run-1: running") || !strings.Contains(errs, "Run run-1: succeeded") {
		t.Fatalf("progress is on stderr:\n%s", errs)
	}

	// failed: exit 1 and ONE object that carries the run's error
	e.data.runBodies["run-1"] = []string{runBody("run-1", "running"), `{"id":"run-1","action":"Upgrade Kubernetes","status":"failed","error":"drain timed out"}`}
	code, out, _ = e.runWait("", nil, args...)
	res = mustJSON(t, out)
	run, _ := res["run"].(map[string]any)
	if msg, _ := res["error"].(string); code != 1 || run["status"] != "failed" || run["error"] != "drain timed out" || !strings.Contains(msg, `status "failed"`) || !strings.Contains(msg, "drain timed out") {
		t.Fatalf("failed: exit %d %q", code, out)
	}

	// something other than succeeded that is not going on is not a success either
	e.data.runBodies["run-1"] = []string{runBody("run-1", "canceled")}
	if code, out, _ := e.runWait("", nil, args...); code != 1 || !strings.Contains(mustJSON(t, out)["error"].(string), `"canceled"`) {
		t.Fatalf("canceled: exit %d %q", code, out)
	}

	// never ends: the timeout is a failure that still says where the run is
	e.data.runBodies["run-1"] = []string{runBody("run-1", "running")}
	code, out, errs = e.runWait("", nil, append(args, "--timeout", "60ms")...)
	res = mustJSON(t, out)
	if code != 1 || !strings.Contains(res["error"].(string), "still running after 60ms") || res["run"].(map[string]any)["status"] != "running" {
		t.Fatalf("timeout: exit %d %q %q", code, out, errs)
	}

	// the API failing while waiting is a failure, not a hang
	delete(e.data.runBodies, "run-1")
	if code, out, _ := e.runWait("", nil, args...); code != 1 || !strings.Contains(mustJSON(t, out)["error"].(string), "HTTP 404") {
		t.Fatalf("api failure: exit %d %q", code, out)
	}

	// text form: the run as the bash detail view showed it, failure as an error on stderr
	e.data.runBodies["run-1"] = []string{`{"id":"run-1","action":"Upgrade Kubernetes","status":"failed","error":"drain timed out","created_at":"2026-01-11T09:44:10Z"}`}
	code, out, errs = e.runWait("", nil, "action", "run", fqdn, "Upgrade Kubernetes", "--profile", "p", "--yes", "--wait")
	if code != 1 || !strings.Contains(out, "Status: ✗ failed") || !strings.Contains(out, "Error:\ndrain timed out") || !strings.Contains(errs, `the run ended with status "failed"`) {
		t.Fatalf("text: exit %d %q %q", code, out, errs)
	}
}

// ---- run list / show -------------------------------------------------------------------------

func TestRunList(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	code, out, _ := e.runIn("", nil, "run", "list", fqdn, "--profile", "p", "-o", "json")
	res := mustJSON(t, out)
	runs := jsonList(t, res, "runs")
	if code != 0 || res["cluster"] != fqdn || len(runs) != 3 || runs[0]["id"] != "run-1" || runs[0]["status"] != "succeeded" || runs[0]["created_at"] != "2026-01-11T09:44:10Z" ||
		runs[2]["status"] != "failed" || runs[1]["error"] != "" {
		t.Fatalf("exit %d %q", code, out)
	}
	code, out, _ = e.runIn("", nil, "run", "list", fqdn, "--profile", "p")
	for _, want := range []string{"STATUS", "✓ succeeded", "⏳ running", "✗ failed", "Upgrade Kubernetes", "2026-01-11 09:44 UTC (1h ago)", "2026-01-11 11:00 UTC (5m ago)", "2026-01-10 08:00 UTC (1d ago)", "run-3"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("%q not in:\n%s", want, out)
		}
	}
	e.data.runs = `[]`
	if code, out, errs := e.runIn("", nil, "run", "list", fqdn, "--profile", "p", "-o", "json"); code != 0 || !strings.Contains(out, `"runs": []`) {
		t.Fatalf("empty: exit %d %q %q", code, out, errs)
	}
	e.data.runs = `null`
	if code, out, _ := e.runIn("", nil, "run", "list", fqdn, "--profile", "p", "-o", "json"); code != 0 || !strings.Contains(out, `"runs": []`) {
		t.Fatalf("null: exit %d %q", code, out)
	}
	if code, errs := func() (int, string) {
		c, _, e2 := e.runIn("", nil, "run", "list", fqdn, "--profile", "p")
		return c, e2
	}(); code != 0 || !strings.Contains(errs, "no cluster runs found") {
		t.Fatalf("empty text: %d %q", code, errs)
	}
}

func TestRunShow(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	code, out, _ := e.runIn("", nil, "run", "show", fqdn, "run-3", "--profile", "p", "-o", "json")
	res := mustJSON(t, out)
	run, _ := res["run"].(map[string]any)
	if code != 0 || res["cluster"] != fqdn || run["id"] != "run-3" || run["status"] != "failed" || run["error"] != "drain timed out" ||
		run["finished_at"] != "2026-01-10T08:10:00Z" || res["error"] != "" {
		t.Fatalf("exit %d %q", code, out) // a failed run is shown, exit 0: show is a query
	}
	code, out, _ = e.runIn("", nil, "run", "show", fqdn, "run-1", "--profile", "p")
	if code != 0 || out != "ID: run-1\nAction: Upgrade Kubernetes\nStatus: ✓ succeeded\nCreated: 2026-01-11 09:44 UTC (1h ago)\nUpdated: 2026-01-11 09:50 UTC (1h ago)\nFinished: 2026-01-11 09:50 UTC (1h ago)\n" {
		t.Fatalf("text: exit %d %q", code, out)
	}
	// a run still going: no finish time, N/A
	code, out, _ = e.runIn("", nil, "run", "show", fqdn, "run-2", "--profile", "p")
	if code != 0 || !strings.Contains(out, "Status: ⏳ running") || !strings.Contains(out, "Finished: N/A\n") {
		t.Fatalf("running: exit %d %q", code, out)
	}
	code, out, _ = e.runIn("", nil, "run", "show", fqdn, "run-3", "--profile", "p")
	if !strings.Contains(out, "\nError:\ndrain timed out\n") {
		t.Fatalf("error block: %q", out)
	}
	// not there
	if code, out, errs := e.runIn("", nil, "run", "show", fqdn, "run-404", "--profile", "p", "-o", "json"); code != 1 || !strings.Contains(errs, "HTTP 404") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("missing: exit %d %q %q", code, out, errs)
	}
	for _, args := range [][]string{{"run", "show"}, {"run", "show", fqdn}, {"run", "show", fqdn, " "}} {
		if code, _, _ := e.runIn("", nil, append(args, "--profile", "p")...); code != ExitUsage {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestRunShowWait(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	// a run that is already over returns at once, with the status deciding the exit code
	for run, want := range map[string]int{"run-1": 0, "run-3": 1} {
		code, out, _ := e.runWait("", nil, "run", "show", fqdn, run, "--profile", "p", "--wait", "-o", "json")
		mustJSON(t, out)
		if code != want || e.data.runGets[run] != 1 {
			t.Errorf("%s: exit %d (want %d), gets %d", run, code, want, e.data.runGets[run])
		}
	}
	// a running one is followed to its end
	e.data.runBodies["run-2"] = []string{runBody("run-2", "running"), runBody("run-2", "running"), runBody("run-2", "succeeded")}
	code, out, _ := e.runWait("", nil, "run", "show", fqdn, "run-2", "--profile", "p", "--wait", "-o", "json")
	if run, _ := mustJSON(t, out)["run"].(map[string]any); code != 0 || run["status"] != "succeeded" || e.data.runGets["run-2"] != 3 {
		t.Fatalf("exit %d %q gets %d", code, out, e.data.runGets["run-2"])
	}
}

// runWait is runIn that fails the test, instead of hanging it, when a wait does not end: a bug in
// the wait loop (no look at the run, no timeout) would otherwise stall until the test timeout.
func (e *env) runWait(stdin string, pr ui.Prompter, args ...string) (int, string, string) {
	e.t.Helper()
	type result struct {
		code      int
		out, errs string
	}
	ch := make(chan result, 1)
	go func() {
		code, out, errs := e.runIn(stdin, pr, args...)
		ch <- result{code, out, errs}
	}()
	select {
	case r := <-ch:
		return r.code, r.out, r.errs
	case <-time.After(10 * time.Second):
		e.t.Fatalf("%v did not finish in 10s: a wait that never ends", args)
		return 0, "", ""
	}
}

// An interrupted wait must not lose the run: the run was started and goes on server-side, and a
// script needs its id (it used to get only {"error":"context canceled"}).
func TestInterruptedWaitStillPrintsTheRun(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.data.runBodies["run-2"] = []string{runBody("run-2", "running")} // never ends
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.ctx = ctx
	time.AfterFunc(60*time.Millisecond, cancel)
	code, out, errs := e.runWait("", nil, "run", "show", fqdn, "run-2", "--profile", "p", "--wait", "-o", "json")
	res := mustJSON(t, out)
	run, _ := res["run"].(map[string]any)
	if code != 130 || run["id"] != "run-2" || run["status"] != "running" || !strings.Contains(res["error"].(string), "interrupted") {
		t.Fatalf("exit %d, want 130 with the run in the object: %q %q", code, out, errs)
	}
}

// A follow-up command this tool prints must work when copied: with two profiles (what cde-init.sh
// seeds) one without --profile fails with "--profile is required".
func TestHintsNameTheProfile(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("nonprod"), e.good("prod"))
	_, _, errs := e.runIn("", nil, "action", "run", fqdn, "act-reboot", "--profile", "nonprod", "--org", "foobar.example", "--yes")
	want := "gluekube-ssh run show " + fqdn + " run-"
	if !strings.Contains(errs, want) || !strings.Contains(errs, "--wait --profile nonprod --org foobar.example") {
		t.Fatalf("the hint lacks --profile/--org:\n%s", errs)
	}
	_, _, errs = e.runIn("", nil, "kubeconfig", fqdn, "--profile", "prod", "--kubeconfig", kubeconfigPath(t), "--local-port", fmt.Sprint(freePort(t)))
	if !strings.Contains(errs, "port-forward "+fqdn+" --local-port") || !strings.Contains(errs, " --profile prod") {
		t.Fatalf("the kubeconfig hint lacks --profile:\n%s", errs)
	}
}
