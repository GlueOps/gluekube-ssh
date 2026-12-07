package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

var uiTerminal = ui.Script{} // a prompter that says it is a terminal

// ghClones makes the fake gh create the directory it was asked to clone into, as gh does.
func ghClones(code int) func(sshRun) (int, string, string) {
	return func(r sshRun) (int, string, string) {
		if code == 0 && len(r.Args) == 4 && filepath.IsAbs(r.Args[3]) {
			_ = os.MkdirAll(filepath.Join(r.Args[3], ".git"), 0o755)
		}
		return code, "", map[bool]string{true: "", false: "gh: could not clone\n"}[code == 0]
	}
}

func TestCloneFreshRepo(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p")) // an http://127.0.0.1 endpoint: the development organisation
	e.gh.onRun = ghClones(0)
	dir := filepath.Join(t.TempDir(), "captain")
	code, out, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir, "-o", "json")
	res := mustJSON(t, out)
	if code != 0 || res["repo"] != "development-captains/"+fqdn || res["dir"] != dir || res["cloned"] != true || res["clean"] != true || res["fetch_error"] != "" {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if len(e.gh.runs) != 1 || strings.Join(e.gh.runs[0].Args, " ") != "repo clone development-captains/"+fqdn+" "+dir {
		t.Fatalf("gh was run as %v", e.gh.runs)
	}
	// without a terminal gh and git fail instead of waiting for a login
	if env := strings.Join(e.gh.runs[0].Env, "\n"); !strings.Contains(env, "GH_PROMPT_DISABLED=1") || !strings.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatal("prompts are not disabled for a script")
	}
	if e.git.runCount() != 0 {
		t.Fatal("git ran for a fresh clone")
	}
	// at a terminal they may ask
	other := filepath.Join(t.TempDir(), "again")
	e.runIn("", &uiTerminal, "clone", fqdn, "--profile", "p", "--dir", other)
	if env := strings.Join(e.gh.runs[1].Env, "\n"); strings.Contains(env, "GH_PROMPT_DISABLED") {
		t.Fatal("prompts are disabled at a terminal")
	}
}

// The organisation follows the endpoint, or is said outright; no API call is needed for either.
func TestCloneGitHubOrg(t *testing.T) {
	e := newEnv(t)
	e.gh.onRun = ghClones(0)
	e.seed(config.Profile{Name: "prod", APIKey: "k", APIEndpoint: "https://autoglue.glueopshosted.com/api/v1"},
		config.Profile{Name: "nonprod", APIKey: "k", APIEndpoint: "https://autoglue.glueopshosted.rocks/api/v1"})
	for profile, want := range map[string]string{"prod": "production-captains", "nonprod": "development-captains"} {
		e.gh.runs = nil
		if code, _, errs := e.runIn("", nil, "clone", fqdn, "--profile", profile, "--dir", filepath.Join(t.TempDir(), "x")); code != 0 || e.gh.runs[0].Args[2] != want+"/"+fqdn {
			t.Fatalf("%s: exit %d %q %v", profile, code, errs, e.gh.runs)
		}
	}
	// --github-org needs no profile at all
	e.gh.runs = nil
	if code, _, errs := e.runIn("", nil, "clone", fqdn, "--github-org", "acme-captains", "--profile", "nope", "--dir", filepath.Join(t.TempDir(), "x")); code != 0 || e.gh.runs[0].Args[2] != "acme-captains/"+fqdn {
		t.Fatalf("exit %d %q", code, errs)
	}
	// several profiles and none named: not guessed
	if code, _, errs := e.runIn("", nil, "clone", fqdn); code != ExitUsage || !strings.Contains(errs, "--github-org") {
		t.Fatalf("exit %d %q", code, errs)
	}
}

func TestCloneFailures(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	dir := filepath.Join(t.TempDir(), "captain")
	e.gh.onRun = ghClones(1)
	code, out, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir, "-o", "json")
	if code != 1 || !strings.Contains(errs, "failed to clone") || !strings.Contains(errs, "gh exited 1") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	e.noGh = true
	if code, _, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir); code != 1 || !strings.Contains(errs, "gh (the GitHub CLI) is required") {
		t.Fatalf("no gh: exit %d %q", code, errs)
	}
}

func TestCloneRefusesWhatCouldBeAnOption(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	for name, args := range map[string][]string{
		"option as name":   {"clone", "--upload-pack=touch /tmp/x"},
		"path as name":     {"clone", "a/b"},
		"dotdot":           {"clone", ".."},
		"git suffix":       {"clone", "x.git"},
		"url as name":      {"clone", "https://evil.example/x"},
		"dash org":         {"clone", fqdn, "--github-org", "-x"},
		"org with a slash": {"clone", fqdn, "--github-org", "a/b"},
		"empty":            {"clone", " "},
		"two names":        {"clone", fqdn, "other"},
	} {
		if code, out, _ := e.runIn("", nil, append(args, "--profile", "p")...); code != ExitUsage || out != "" {
			t.Errorf("%s: exit %d %q, want 2", name, code, out)
		}
	}
	if e.gh.runCount() != 0 || e.git.runCount() != 0 {
		t.Fatal("gh or git ran for a refused name")
	}
	// a directory that looks like an option is made absolute first
	e.gh.onRun = nil
	e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", "--help")
	if len(e.gh.runs) != 1 || !filepath.IsAbs(e.gh.runs[0].Args[3]) || !strings.HasSuffix(e.gh.runs[0].Args[3], "/--help") {
		t.Fatalf("%v", e.gh.runs)
	}
}

// An existing clone is inspected and never changed.
func TestCloneExistingRepoIsOnlyChecked(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	dir := filepath.Join(t.TempDir(), "captain")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	status := ""
	e.git.onRun = func(r sshRun) (int, string, string) {
		if r.has("status") {
			return 0, status, ""
		}
		return 0, "", ""
	}
	cases := []struct {
		name, porcelain string
		clean           bool
		warn            string
		unc             bool
		ahead, behind   float64
	}{
		{"up to date", "## main...origin/main\n", true, "", false, 0, 0},
		{"dirty", "## main...origin/main\n M a.txt\n?? b\n", false, "uncommitted changes", true, 0, 0},
		{"unpushed", "## main...origin/main [ahead 2]\n", false, "2 unpushed commit(s)", false, 2, 0},
		{"unpulled", "## main...origin/main [behind 5]\n", false, "5 commit(s) behind origin (unpulled)", false, 0, 5},
		// the bash pattern missed this one and called it up to date
		{"diverged", "## main...origin/main [ahead 1, behind 2]\n", false, "1 unpushed commit(s), is 2 commit(s) behind", false, 1, 2},
	}
	for _, c := range cases {
		status = c.porcelain
		e.git.runs = nil
		code, out, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir, "-o", "json")
		res := mustJSON(t, out)
		if code != 0 || res["cloned"] != false || res["clean"] != c.clean || res["uncommitted"] != c.unc || res["ahead"] != c.ahead || res["behind"] != c.behind || res["branch"] != "main" || res["upstream"] != "origin/main" {
			t.Errorf("%s: exit %d %q %q", c.name, code, out, errs)
		}
		if got := e.git.runs; len(got) != 2 || strings.Join(got[0].Args, " ") != "-C "+dir+" fetch origin" || strings.Join(got[1].Args, " ") != "-C "+dir+" status --porcelain --branch" {
			t.Errorf("%s: git was run as %v", c.name, got)
		}
		// text form says it, without failing
		_, _, errs = e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir)
		if c.clean && !strings.Contains(errs, "Repository is up to date") || !c.clean && !strings.Contains(errs, c.warn) {
			t.Errorf("%s: text %q", c.name, errs)
		}
	}
	if e.gh.runCount() != 0 {
		t.Fatal("gh ran for an existing clone")
	}
	for _, r := range e.git.runs {
		for _, a := range r.Args {
			if a == "pull" || a == "checkout" || a == "reset" || a == "clean" || a == "merge" {
				t.Fatalf("an existing clone was changed: %v", r.Args)
			}
		}
	}

	// offline: the fetch fails, the local status is still given, and it is not "clean"
	status = "## main...origin/main\n"
	e.git.onRun = func(r sshRun) (int, string, string) {
		if r.has("fetch") {
			return 128, "", "fatal: unable to access 'https://github.com/x': Could not resolve host\n"
		}
		return 0, status, ""
	}
	code, out, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir, "-o", "json")
	res := mustJSON(t, out)
	if code != 0 || res["clean"] != false || !strings.Contains(res["fetch_error"].(string), "Could not resolve host") || !strings.Contains(errs, "git fetch origin failed") {
		t.Fatalf("offline: exit %d %q %q", code, out, errs)
	}

	// git status failing is a failure
	e.git.onRun = func(r sshRun) (int, string, string) {
		if r.has("status") {
			return 128, "", "fatal: not a git repository\n"
		}
		return 0, "", ""
	}
	if code, _, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", dir); code != 1 || !strings.Contains(errs, "git status") {
		t.Fatalf("status failure: exit %d %q", code, errs)
	}
}

func TestCloneRefusesADirectoryThatIsNotARepository(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	plain := t.TempDir()
	if code, _, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", plain, "-o", "json"); code != 1 || !strings.Contains(errs, "already exists (not a git repository)") {
		t.Fatalf("exit %d %q", code, errs)
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := e.runIn("", nil, "clone", fqdn, "--profile", "p", "--dir", file); code != 1 || !strings.Contains(errs, "is not a directory") {
		t.Fatalf("file: exit %d %q", code, errs)
	}
	if e.gh.runCount() != 0 || e.git.runCount() != 0 {
		t.Fatal("gh or git ran")
	}
}
