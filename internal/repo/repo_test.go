package repo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitHubOrg(t *testing.T) {
	for endpoint, want := range map[string]string{
		"https://autoglue.glueopshosted.com/api/v1":             ProductionOrg,
		"https://glueopshosted.com/api/v1":                      ProductionOrg,
		"https://AutoGlue.GlueOpsHosted.COM/api/v1":             ProductionOrg,
		"https://autoglue.glueopshosted.rocks/api/v1":           DevelopmentOrg,
		"http://127.0.0.1:8080/api/v1":                          DevelopmentOrg,
		"https://example.com/glueopshosted.com":                 DevelopmentOrg, // the bash test was on the text
		"https://glueopshosted.com.evil.example/api/v1":         DevelopmentOrg,
		"https://evil.example/?next=autoglue.glueopshosted.com": DevelopmentOrg,
		"https://notglueopshosted.com/api/v1":                   DevelopmentOrg,
		"":                                                      DevelopmentOrg,
		"::not a url":                                           DevelopmentOrg,
	} {
		if got := GitHubOrg(endpoint); got != want {
			t.Errorf("GitHubOrg(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

func TestValidName(t *testing.T) {
	for s, want := range map[string]bool{
		"nonprod.foobar.onglueops.com": true, "a": true, "production-captains": true, "a_b-c.d": true,
		"": false, ".": false, "..": false, "-rf": false, "--upload-pack=x": false, "a/b": false, "a b": false, "a;b": false,
		"a\nb": false, "x.git": false, "https://x/y": false, ".hidden": false, "a:b": false,
	} {
		if got := ValidName(s); got != want {
			t.Errorf("ValidName(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestParseStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want Status
	}{
		"clean":         {"## main...origin/main\n", Status{Branch: "main", Upstream: "origin/main"}},
		"ahead":         {"## main...origin/main [ahead 2]\n", Status{Branch: "main", Upstream: "origin/main", Ahead: 2}},
		"behind":        {"## main...origin/main [behind 3]\n", Status{Branch: "main", Upstream: "origin/main", Behind: 3}},
		"diverged":      {"## main...origin/main [ahead 1, behind 12]\n", Status{Branch: "main", Upstream: "origin/main", Ahead: 1, Behind: 12}},
		"dirty":         {"## main...origin/main\n M file.txt\n", Status{Branch: "main", Upstream: "origin/main", Uncommitted: true}},
		"untracked":     {"## main...origin/main\n?? new.txt\n", Status{Branch: "main", Upstream: "origin/main", Uncommitted: true}},
		"everything":    {"## feat/x...origin/feat/x [ahead 1, behind 1]\nA  a\n?? b\n", Status{Branch: "feat/x", Upstream: "origin/feat/x", Uncommitted: true, Ahead: 1, Behind: 1}},
		"no upstream":   {"## main\n", Status{Branch: "main"}},
		"upstream gone": {"## main...origin/main [gone]\n", Status{Branch: "main", Upstream: "origin/main"}},
		"no commits":    {"## No commits yet on main\n", Status{Branch: "No commits yet on main"}},
		"detached":      {"## HEAD (no branch)\n", Status{Branch: "HEAD (no branch)"}},
		"empty":         {"", Status{}},
		"crlf":          {"## main...origin/main [ahead 1]\r\n", Status{Branch: "main", Upstream: "origin/main", Ahead: 1}},
	} {
		if got := ParseStatus(tc.in); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
	if !(Status{}).Clean() || (Status{Ahead: 1}).Clean() || (Status{Behind: 1}).Clean() || (Status{Uncommitted: true}).Clean() {
		t.Fatal("Clean")
	}
}

// The parser against what real git prints, including the diverged case the bash script got wrong.
func TestParseStatusAgainstRealGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	run := func(wd string, args ...string) string {
		t.Helper()
		cmd := exec.Command(git, args...)
		cmd.Dir = wd
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	origin, a, b := filepath.Join(dir, "origin.git"), filepath.Join(dir, "a"), filepath.Join(dir, "b")
	run(dir, "init", "--bare", "-b", "main", origin)
	run(dir, "clone", origin, a)
	commit := func(wd, file string) {
		if err := os.WriteFile(filepath.Join(wd, file), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
		run(wd, "add", file)
		run(wd, "commit", "-m", file)
	}
	commit(a, "one")
	run(a, "push", "-u", "origin", "main")
	run(dir, "clone", origin, b)

	status := func(wd string) Status { return ParseStatus(run(wd, "status", "--porcelain", "--branch")) }
	if st := status(b); !st.Clean() || st.Branch != "main" || st.Upstream != "origin/main" {
		t.Fatalf("clean: %+v", st)
	}
	commit(a, "two")
	run(a, "push")
	run(b, "fetch", "origin")
	if st := status(b); st.Behind != 1 || st.Ahead != 0 || st.Clean() {
		t.Fatalf("behind: %+v", st)
	}
	commit(b, "local")
	if st := status(b); st.Behind != 1 || st.Ahead != 1 || st.Clean() { // "[ahead 1, behind 1]"
		t.Fatalf("diverged: %+v\n%s", st, run(b, "status", "--porcelain", "--branch"))
	}
	if err := os.WriteFile(filepath.Join(b, "dirty"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := status(b); !st.Uncommitted || !strings.Contains(run(b, "status", "--porcelain"), "dirty") {
		t.Fatalf("dirty: %+v", st)
	}
}
