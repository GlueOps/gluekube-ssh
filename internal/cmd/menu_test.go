package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"context"
	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/kube"
	"github.com/glueops/gluekube-ssh/internal/ui"
	"os/signal"
	"syscall"
	"time"
)

const (
	clusterTitle = "Cluster: " + fqdn + " (• ready) - What would you like to do?"
	cloneItem    = "📦 Clone Captain Repository (" + fqdn + ")"
	bastionLabel = "[BASTION] bastion - Public: 203.0.113.9, Private: 10.0.0.2"
	masterLabel  = "[MASTER] m1 - Public: N/A, Private: 10.0.0.3"
)

// menuEnv is an env whose menu can run: a fake gh that lists and clones, and HOME and the working
// directory in temp dirs (the menu writes ~/.kube/config and clones into ./).
func menuEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.seed(e.good("p"))
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	e.gh.onRun = func(r sshRun) (int, string, string) {
		if r.has("list") {
			return 0, "nonprod.foobar.example\nrepo-only.foobar.example\nunrelated.other.example\n", ""
		}
		return ghClones(0)(r)
	}
	return e
}

// menu runs the menu with the answers; it returns the prompter so a test can read what was asked.
func (e *env) menu(answers []string, args ...string) (int, string, string, *ui.Script) {
	e.t.Helper()
	pr := &ui.Script{Answers: answers}
	code, out, errs := e.runIn("", pr, append([]string{"menu"}, args...)...)
	return code, out, errs, pr
}

func asked(pr *ui.Script, kind string) []string {
	var out []string
	for _, q := range pr.Asked {
		if strings.HasPrefix(q, kind+" ") {
			out = append(out, strings.TrimPrefix(q, kind+" "))
		}
	}
	return out
}

func ends(t *testing.T, code int, pr *ui.Script, errs string) {
	t.Helper()
	if code != 0 || len(pr.Answers) != 0 {
		t.Fatalf("exit %d, %d answers left over %v\n%s", code, len(pr.Answers), pr.Answers, errs)
	}
}

func TestMenuBrowsesToAServerAndSSHes(t *testing.T) {
	e := menuEnv(t)
	port := fmt.Sprint(freePort(t))
	code, _, errs, pr := e.menu([]string{
		"foobar.example", fqdn, itemSSH,
		bastionLabel, masterLabel, ui.Back, // two sessions, then back out of the server list
		ui.Back, ui.Back, ui.Back, // cluster menu, clusters, organizations
	}, "--profile", "p", "--local-port", port)
	ends(t, code, pr, errs)

	// the lists are what the commands say, in the bash menu's wording
	titles := strings.Join(asked(pr, "CHOOSE"), "\n")
	for _, want := range []string{"Select organization:", "Select cluster:", clusterTitle, "Select server to SSH into:"} {
		if !strings.Contains(titles, want) {
			t.Errorf("%q was not asked:\n%s", want, titles)
		}
	}
	// each session ran the ssh command: the bastion directly, the node through it
	if len(e.ssh.runs) != 2 {
		t.Fatalf("%d ssh runs", len(e.ssh.runs))
	}
	if j := e.ssh.runs[0].joined(); !strings.HasSuffix(j, "cluster@203.0.113.9") || strings.Contains(j, "ProxyCommand") {
		t.Fatalf("bastion: %s", j)
	}
	if j := e.ssh.runs[1].joined(); !strings.HasSuffix(j, "cluster@10.0.0.3") || !strings.Contains(j, "-W %h:%p cluster@203.0.113.9") {
		t.Fatalf("node: %s", j)
	}
	if len(asked(pr, "PAUSE")) != 0 {
		t.Fatalf("a session that went well needs no pause: %v", asked(pr, "PAUSE"))
	}
	if left := agentDirsLeft(e); len(left) != 0 {
		t.Fatalf("agent left behind: %v", left)
	}
}

// The cluster list is AutoGlue's clusters and the org's captain repositories that have none.
func TestMenuClusterListIsAutoGlueAndRepoOnly(t *testing.T) {
	e := menuEnv(t)
	got := ""
	pr := &ui.Script{Answers: []string{"foobar.example", ui.Back, ui.Back}}
	code, _, errs := e.runIn("", pr, "menu", "--profile", "p")
	ends(t, code, pr, errs)
	for _, q := range pr.Asked {
		if strings.HasPrefix(q, "CHOOSE Select cluster:") {
			got = q
		}
	}
	if got == "" {
		t.Fatal("no cluster list")
	}
	// not offered: a repo of another org, and the cluster twice
	if e.gh.runCount() != 1 || !strings.Contains(e.gh.runs[0].joined(), "repo list development-captains --limit 200 --json name -q .[].name") {
		t.Fatalf("gh: %v", e.gh.runs)
	}
	// the script validates each answer against the options, so the two entries are proven by using them
	pr = &ui.Script{Answers: []string{"foobar.example", fqdn, ui.Back, repoOnlyLabelFor("repo-only.foobar.example"), ui.Back, ui.Back, ui.Back}}
	code, _, errs = e.runIn("", pr, "menu", "--profile", "p")
	ends(t, code, pr, errs)

	// without gh (or when it fails) the AutoGlue clusters are still there
	e.noGh = true
	pr = &ui.Script{Answers: []string{"foobar.example", fqdn, ui.Back, ui.Back, ui.Back}}
	code, _, errs = e.runIn("", pr, "menu", "--profile", "p")
	ends(t, code, pr, errs)
	e.noGh = false
	e.gh.onRun = func(sshRun) (int, string, string) { return 1, "", "gh: not logged in" }
	pr = &ui.Script{Answers: []string{"foobar.example", fqdn, ui.Back, ui.Back, ui.Back}}
	code, _, errs = e.runIn("", pr, "menu", "--profile", "p")
	ends(t, code, pr, errs)
}

func repoOnlyLabelFor(name string) string { return name + repoOnlyLabel }

func TestMenuOrgWithNothingInIt(t *testing.T) {
	e := menuEnv(t)
	e.noGh = true
	pr := &ui.Script{Answers: []string{"other.example", ui.Back}}
	code, _, errs := e.runIn("", pr, "menu", "--profile", "p")
	ends(t, code, pr, errs)
	if !strings.Contains(errs, "No clusters found in organization 'other.example'") || len(asked(pr, "PAUSE")) != 1 {
		t.Fatalf("pause %v %q", asked(pr, "PAUSE"), errs)
	}
}

func TestMenuQuickConnectKubeconfigAndAnsible(t *testing.T) {
	e := menuEnv(t)
	port := freePort(t)
	code, _, errs, pr := e.menu([]string{
		"foobar.example", fqdn,
		itemQuick, // the one master is used without asking
		itemKubeconf,
		itemAnsible,
		ui.Back, ui.Back, ui.Back,
	}, "--profile", "p", "--local-port", fmt.Sprint(port))
	ends(t, code, pr, errs)
	// the menu has its own items for these: the commands' "run this next" hints are noise there
	if strings.Contains(errs, "Reach the API with") || strings.Contains(errs, "Stop it with") {
		t.Fatalf("a command line hint shows inside the menu:\n%s", errs)
	}

	cfg, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".kube", "config"))
	if err != nil || !kube.Ours(cfg) || !strings.Contains(string(cfg), fmt.Sprintf("https://127.0.0.1:%d", port)) {
		t.Fatalf("kubeconfig: %v\n%s", err, cfg)
	}
	var forwarded bool
	for _, r := range e.ssh.runs {
		if r.has("-N") && strings.Contains(r.joined(), fmt.Sprintf("-L %d:localhost:6443", port)) {
			forwarded = true
		}
	}
	if !forwarded {
		t.Fatalf("no forward on the menu's port %d: %v", port, e.ssh.runs)
	}
	if e.docker.runCount() != 1 || dockerEnv(e.docker.runs[0])["GLUEKUBE_CLUSTER_NAME"] != fqdn {
		t.Fatalf("docker runs: %d", e.docker.runCount())
	}
	// output that would scroll away is held: after quick connect and after the kubeconfig
	if n := len(asked(pr, "PAUSE")); n != 2 {
		t.Fatalf("pauses %d", n)
	}
}

func TestMenuPortForwardStartsShowsAndStops(t *testing.T) {
	e := menuEnv(t)
	port := freePort(t)
	label := "[MASTER] m1 (ready)"
	code, _, errs, pr := e.menu([]string{
		"foobar.example", fqdn, itemForward,
		label,       // start
		itemStopFwd, // see it active, stop it
		label,       // start again
		ui.Back,     // leaving the menu stops it
		ui.Back, ui.Back, ui.Back,
	}, "--profile", "p", "--local-port", fmt.Sprint(port))
	ends(t, code, pr, errs)
	if strings.Contains(errs, "Stop it with") {
		t.Fatalf("a command line hint shows inside the menu:\n%s", errs)
	}

	var active []string
	for _, q := range asked(pr, "CHOOSE") {
		if strings.Contains(q, "Port forward active") {
			active = append(active, q)
		}
	}
	if len(active) != 2 || !strings.Contains(active[0], fmt.Sprintf("localhost:%d -> m1:6443 (PID: 4243)", port)) {
		t.Fatalf("active lines: %q", active)
	}
	if len(e.ssh.start) != 2 || fmt.Sprint(e.procs.stoppedPIDs()) != "[4243 4244]" {
		t.Fatalf("starts %d stopped %v", len(e.ssh.start), e.procs.stoppedPIDs())
	}
	if es, _ := (forward.Store{Dir: e.state}).Load(); len(es) != 0 {
		t.Fatalf("still recorded: %+v", es)
	}
}

func TestMenuClusterActions(t *testing.T) {
	e := menuEnv(t)
	run1 := "[✓ succeeded] Upgrade Kubernetes - 2026-01-11 09:44 UTC (1h ago)"
	code, out, errs, pr := e.menu([]string{
		"foobar.example", fqdn, itemActions,
		itemTrigger, "[Upgrade Kubernetes] Upgrade the cluster", "yes", ui.Back, // the command asks before it runs
		itemView, run1, ui.Back,
		ui.Back, ui.Back, ui.Back, ui.Back,
	}, "--profile", "p")
	ends(t, code, pr, errs)
	if got := strings.Join(e.data.posts, "|"); got != "POST /clusters/c2/actions/act-up/runs org=o2" {
		t.Fatalf("posts %s", got)
	}
	if !contains(pr.Asked, `CONFIRM Run action "Upgrade Kubernetes" on cluster `+fqdn+"?") {
		t.Fatalf("the action was not confirmed: %v", pr.Asked)
	}
	if strings.Contains(errs, "Follow it with") {
		t.Fatalf("a shell hint is shown inside the menu:\n%s", errs)
	}
	if !strings.Contains(out, "ID: run-1") || !strings.Contains(out, "Status: ✓ succeeded") {
		t.Fatalf("run details were not shown:\n%s", out)
	}
	// two actions can share a label: the menu runs the one picked, by its id
	e.data.posts = nil
	code, _, errs, pr = e.menu([]string{"foobar.example", fqdn, itemActions, itemTrigger, "[Dup] a", "yes", ui.Back, ui.Back, ui.Back, ui.Back, ui.Back}, "--profile", "p")
	ends(t, code, pr, errs)
	if got := strings.Join(e.data.posts, "|"); got != "POST /clusters/c2/actions/act-dup1/runs org=o2" {
		t.Fatalf("posts %s", got)
	}
	// a run that is still going is shown once and the menu comes back: following it held the screen for
	// up to 30 minutes with Ctrl-C as the only way out (Refresh in the list looks again)
	e.data.runBodies["run-2"] = []string{runBody("run-2", "running"), runBody("run-2", "succeeded")}
	running := "[⏳ running] Reboot nodes - 2026-01-11 11:00 UTC (5m ago)"
	code, out, errs, pr = e.menu([]string{"foobar.example", fqdn, itemActions, itemView, running, ui.Back, ui.Back, ui.Back, ui.Back, ui.Back}, "--profile", "p")
	ends(t, code, pr, errs)
	if e.data.runGets["run-2"] != 1 || !strings.Contains(out, "Status: ⏳ running") {
		t.Fatalf("gets %d\n%s", e.data.runGets["run-2"], out)
	}
	// a "no" runs nothing
	e.data.posts = nil
	code, _, errs, pr = e.menu([]string{"foobar.example", fqdn, itemActions, itemTrigger, "[Reboot nodes] No description", "no", ui.Back, ui.Back, ui.Back, ui.Back, ui.Back}, "--profile", "p")
	ends(t, code, pr, errs)
	if len(e.data.posts) != 0 {
		t.Fatalf("declined, but posted: %v", e.data.posts)
	}
	if n := len(asked(pr, "PAUSE")); n != 0 {
		t.Fatalf("a no to the question holds the screen (%d pauses): the bash menu went straight back", n)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestMenuCloneRepoOnlyAndOpenShell(t *testing.T) {
	e := menuEnv(t)
	repoOnly := "repo-only.foobar.example"
	code, _, errs, pr := e.menu([]string{
		"foobar.example", repoOnlyLabelFor(repoOnly),
		"📦 Clone Captain Repository (" + repoOnly + ")", itemShell,
		ui.Back, ui.Back,
	}, "--profile", "p")
	ends(t, code, pr, errs)
	cwd, _ := os.Getwd()
	if len(e.shells) != 1 || e.shells[0] != filepath.Join(cwd, repoOnly) {
		t.Fatalf("shells %v, want [%s]", e.shells, filepath.Join(cwd, repoOnly))
	}
	if _, err := os.Stat(filepath.Join(cwd, repoOnly, ".git")); err != nil {
		t.Fatalf("not cloned: %v", err)
	}
	// a repository with no cluster offers only the clone
	cloned := false
	for _, r := range e.gh.runs {
		if strings.Contains(r.joined(), "repo clone development-captains/"+repoOnly) {
			cloned = true
		}
	}
	if !cloned {
		t.Fatalf("gh was run as %v", e.gh.runs)
	}
	// a clone that fails is read, not skipped
	e.gh.onRun = func(r sshRun) (int, string, string) {
		if r.has("list") {
			return 0, repoOnly + "\n", ""
		}
		return 1, "", "gh: could not clone\n"
	}
	other := "repo-only.foobar.example"
	_ = os.RemoveAll(filepath.Join(cwd, other))
	code, _, errs, pr = e.menu([]string{"foobar.example", repoOnlyLabelFor(other), "📦 Clone Captain Repository (" + other + ")", ui.Back, ui.Back}, "--profile", "p")
	ends(t, code, pr, errs)
	if !strings.Contains(errs, "failed to clone") || len(asked(pr, "PAUSE")) != 1 {
		t.Fatalf("pause %v %q", asked(pr, "PAUSE"), errs)
	}
}

func TestMenuProfileManager(t *testing.T) {
	e := menuEnv(t)
	code, _, errs, pr := e.menu([]string{
		itemAddProfile, "dev2", goodKey, endpointCustom, e.api.URL, // the command checks the key with the API
		itemAddProfile, "bad", "not-the-key", endpointCustom, e.api.URL, // refused: nothing saved, and the error is held
		itemDeleteProfile, "dev2", "yes", // the command asks
		itemSelectProfile, "p", ui.Back, // browse the organisations, back to the manager
		itemQuit,
	})
	ends(t, code, pr, errs)
	f := e.file()
	if names := strings.Join(f.Names(), ","); names != "p" {
		t.Fatalf("profiles %s", names)
	}
	if !strings.Contains(errs, "profile \"dev2\" saved") || !strings.Contains(errs, "HTTP 401") || !strings.Contains(errs, `profile "dev2" removed`) {
		t.Fatalf("stderr:\n%s", errs)
	}
	if n := len(asked(pr, "PAUSE")); n != 1 {
		t.Fatalf("only the refused key is held on screen, got %d pauses", n)
	}
	noSecrets(t, errs)
	if strings.Contains(errs, goodKey) || strings.Contains(errs, "not-the-key") {
		t.Fatal("an API key was printed")
	}
}

func TestMenuProfileManagerEdges(t *testing.T) {
	e := newEnv(t) // no profiles
	pr := &ui.Script{Answers: []string{itemSelectProfile, itemDeleteProfile, itemAddProfile, "", itemQuit}}
	code, _, errs := e.runIn("", pr, "menu")
	ends(t, code, pr, errs)
	if !strings.Contains(errs, "No profiles configured. Please add one first.") || !strings.Contains(errs, "No profiles to delete.") || len(asked(pr, "PAUSE")) != 2 {
		t.Fatalf("%v %q", asked(pr, "PAUSE"), errs)
	}
	// Esc at the manager leaves it
	pr = &ui.Script{Answers: []string{ui.Back}}
	if code, _, errs := e.runIn("", pr, "menu"); code != 0 {
		t.Fatalf("exit %d %q", code, errs)
	}
}

func TestMenuFailuresAreHeldAndExit1(t *testing.T) {
	e := menuEnv(t)
	e.seed(e.good("p"), config1("wrong", e.api.URL, "bad-key"))
	pr := &ui.Script{Answers: []string{}}
	code, _, errs := e.runIn("", pr, "menu", "--profile", "wrong")
	if code != 1 || !strings.Contains(errs, "HTTP 401") || len(asked(pr, "PAUSE")) != 1 {
		t.Fatalf("exit %d pauses %v %q", code, asked(pr, "PAUSE"), errs)
	}
}

func TestMenuNeedsATerminalAndAGoodProfile(t *testing.T) {
	e := menuEnv(t)
	n := e.ssh.runCount()
	for name, tc := range map[string]struct {
		pr   ui.Prompter
		args []string
	}{
		"no terminal":     {nil, []string{"menu", "--profile", "p"}},
		"json":            {&ui.Script{}, []string{"menu", "--profile", "p", "-o", "json"}},
		"unknown profile": {&ui.Script{}, []string{"menu", "--profile", "nope"}},
		"bad local port":  {&ui.Script{}, []string{"menu", "--profile", "p", "--local-port", "0"}},
		"an argument":     {&ui.Script{}, []string{"menu", "extra"}},
	} {
		code, _, errs := e.runIn("", tc.pr, tc.args...)
		if code != ExitUsage || errs == "" {
			t.Errorf("%s: exit %d %q, want 2", name, code, errs)
		}
	}
	if e.ssh.runCount() != n {
		t.Fatal("something ran")
	}
}

func TestMenuArgs(t *testing.T) {
	for name, tc := range map[string]struct {
		argv0 string
		in    []string
		want  string
	}{
		"old name, nothing":         {"/usr/local/bin/gluekube_ssh", nil, "menu"},
		"old name, profile":         {"gluekube_ssh", []string{"--profile", "p"}, "menu --profile p"},
		"old name, profile=":        {"/x/gluekube_ssh", []string{"--profile=p"}, "menu --profile=p"},
		"old name, a command":       {"gluekube_ssh", []string{"cluster", "list"}, "cluster list"},
		"old name, headless form":   {"gluekube_ssh", []string{"--profile", "p", "--cluster", "c", "--kubectl"}, "--profile p --cluster c --kubectl"},
		"old name, help":            {"gluekube_ssh", []string{"--help"}, "--help"},
		"new name, nothing is help": {"gluekube-ssh", nil, ""},
		"new name, profile only":    {"/usr/bin/gluekube-ssh", []string{"--profile", "p"}, "--profile p"},
		"other name":                {"/usr/bin/other", nil, ""},
	} {
		if got := strings.Join(menuArgs(tc.argv0, tc.in), " "); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func config1(name, endpoint, key string) config.Profile {
	return config.Profile{Name: name, APIKey: key, APIEndpoint: endpoint}
}

// Every command of the menu gets the profile, and the organisation once one is chosen.
func TestMenuPassesTheSelectionToItsCommands(t *testing.T) {
	a := NewApp("v0", "c", io.Discard, io.Discard)
	a.Root() // reads the flags and environment
	m := &menu{a: a, profile: "nonprod", org: "acme.example"}
	if got := strings.Join(m.global(false), " "); got != "--profile nonprod" {
		t.Fatalf("%q", got)
	}
	if got := strings.Join(m.global(true), " "); got != "--profile nonprod --org acme.example" {
		t.Fatalf("%q", got)
	}
}

// One Ctrl-C during an item ends that item and nothing else. Main's context is cancelled by the same
// SIGINT, and every list the menu loads afterwards used to inherit it: the next screen failed and the
// menu exited 1. This sends a real SIGINT to the test process the way a terminal does.
func TestMenuSurvivesCtrlCDuringAnItem(t *testing.T) {
	e := menuEnv(t)
	mainCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // as Main
	defer stop()
	e.ctx = mainCtx
	e.ssh.onRun = func(sshRun) (int, string, string) {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Error(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for mainCtx.Err() == nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		return 130, "", ""
	}
	port := fmt.Sprint(freePort(t))
	code, _, errs, pr := e.menu([]string{
		"foobar.example", fqdn, itemSSH,
		bastionLabel,                       // Ctrl-C ends this session
		ui.Back, ui.Back, ui.Back, ui.Back, // server list, cluster menu, then the cluster and org lists, which need a live context
	}, "--profile", "p", "--local-port", port)
	if mainCtx.Err() == nil {
		t.Fatal("the test did not cancel Main's context: it proves nothing")
	}
	ends(t, code, pr, errs)
}

// Ctrl-C while the menu loads a list (organisations, clusters, ...) stops the load at once, as it does
// an item. The load used to run on the menu's own context, which Ctrl-C does not cancel: it waited out
// the API's timeout.
func TestMenuCtrlCStopsAListLoad(t *testing.T) {
	e := menuEnv(t)
	e.data.hang = make(chan struct{})
	defer close(e.data.hang)
	mainCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // as Main
	defer stop()
	e.ctx = mainCtx
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()
	done := make(chan struct{})
	var errs string
	go func() {
		defer close(done)
		_, _, errs, _ = e.menu([]string{ui.Back}, "--profile", "p")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Ctrl-C did not stop the list load")
	}
	if !strings.Contains(errs, "interrupted") {
		t.Fatalf("stderr: %q", errs)
	}
}
