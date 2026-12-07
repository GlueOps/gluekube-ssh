package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/repo"
	"github.com/glueops/gluekube-ssh/internal/sshx"
)

// gitEnv is the environment of gh and git: without a terminal they must fail, not wait for a login.
func (a *App) gitEnv() []string {
	env := os.Environ()
	if !a.Prompt.Interactive() {
		env = append(env, "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0")
	}
	return env
}

func (a *App) cloneCmd() *cobra.Command {
	var dir, ghOrg string
	c := &cobra.Command{
		Use:   "clone <cluster-fqdn>",
		Short: "Clone the cluster's captain repository (or check the clone you have)",
		Long: `Clone the captain repository, which is named after the cluster, with gh (so its login is used). The
GitHub organisation is production-captains for the hosted .com AutoGlue API and development-captains for
anything else; --github-org says it outright. The directory is ./<cluster> unless --dir says otherwise.

If the directory is already a git repository nothing in it is changed: it is fetched and checked, and
what needs attention (uncommitted changes, commits to push, commits to pull) is reported. A directory
that is not a git repository is an error. -o json prints
{repo, dir, cloned, branch, upstream, clean, uncommitted, ahead, behind, fetch_error}.`,
		Example: `  gluekube-ssh clone nonprod.foobar.onglueops.com --profile nonprod
  gluekube-ssh clone nonprod.foobar.onglueops.com --github-org development-captains --dir /workspaces/captain`,
		Args: cobra.ExactArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			name, err := clusterArg(args)
			if err != nil {
				return err
			}
			if !repo.ValidName(name) {
				return usage("%q cannot be a repository name: use letters, digits, '.', '_' and '-'", name)
			}
			if ghOrg == "" {
				p, err := a.profile()
				if err != nil {
					return fmt.Errorf("%w (or say the GitHub organisation with --github-org)", err)
				}
				ghOrg = repo.GitHubOrg(p.APIEndpoint)
			}
			if !repo.ValidName(ghOrg) {
				return usage("--github-org %q is not a GitHub organisation name", ghOrg)
			}
			if dir == "" {
				dir = name
			}
			abs, err := filepath.Abs(dir) // absolute: never taken for an option by gh or git
			if err != nil {
				return err
			}
			full := ghOrg + "/" + name
			res := map[string]any{"repo": full, "dir": abs, "cloned": false, "branch": "", "upstream": "", "clean": false,
				"uncommitted": false, "ahead": 0, "behind": 0, "fetch_error": ""}

			st, err := os.Stat(abs)
			switch {
			case err == nil && !st.IsDir():
				return fmt.Errorf("%s exists and is not a directory", abs)
			case err == nil:
				if _, gerr := os.Stat(filepath.Join(abs, ".git")); gerr != nil {
					return fmt.Errorf("directory %s already exists (not a git repository)", abs)
				}
				return a.checkClone(cmd, abs, res)
			case !os.IsNotExist(err):
				return err
			}

			if _, err := a.LookPath("gh"); err != nil {
				return fmt.Errorf("gh (the GitHub CLI) is required to clone, and was not found in PATH")
			}
			a.printer().Info("Cloning %s into %s...", full, abs)
			code, err := a.Gh.Run(cmd.Context(), sshx.Cmd{Args: []string{"repo", "clone", full, abs}, Env: a.gitEnv(), Stdout: a.Err, Stderr: a.Err})
			if err != nil {
				return fmt.Errorf("run gh: %w", err)
			}
			if code != 0 {
				return fmt.Errorf("failed to clone %s (gh exited %d)", full, code)
			}
			res["cloned"], res["clean"] = true, true
			if a.opts().Output == "json" {
				return a.writeJSON(res)
			}
			a.printer().Success("Repository cloned to %s", abs)
			return nil
		}),
	}
	c.Flags().StringVar(&dir, "dir", "", "where to clone to (default: ./<cluster>)")
	c.Flags().StringVar(&ghOrg, "github-org", "", "GitHub organisation of the repository (default: from the profile's endpoint)")
	return c
}

// checkClone fetches an existing clone and says what needs attention. Nothing in it is changed
// (no pull, no checkout); a fetch that fails (offline) is noted and the local status still given.
func (a *App) checkClone(cmd *cobra.Command, dir string, res map[string]any) error {
	if _, err := a.LookPath("git"); err != nil {
		return fmt.Errorf("git is required to check %s, and was not found in PATH", dir)
	}
	ctx := cmd.Context()
	git := func(args ...string) (int, string, string, error) {
		var out, errb limitBuffer
		out.max, errb.max = 1<<20, 8<<10
		code, err := a.Git.Run(ctx, sshx.Cmd{Args: append([]string{"-C", dir}, args...), Env: a.gitEnv(), Stdout: &out, Stderr: &errb})
		return code, out.String(), errb.String(), err
	}
	a.printer().Note("Checking the repository in %s...", dir)
	fetchErr := ""
	code, _, errs, err := git("fetch", "origin")
	switch {
	case err != nil:
		return fmt.Errorf("run git: %w", err)
	case code != 0:
		fetchErr = fmt.Sprintf("git fetch origin failed (exit %d): %s", code, tail(errs))
		a.printer().Warn("%s", fetchErr)
	}
	code, out, errs, err := git("status", "--porcelain", "--branch")
	if err != nil {
		return fmt.Errorf("run git: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("git status in %s failed (exit %d): %s", dir, code, tail(errs))
	}
	st := repo.ParseStatus(out)
	res["branch"], res["upstream"], res["uncommitted"], res["ahead"], res["behind"] = st.Branch, st.Upstream, st.Uncommitted, st.Ahead, st.Behind
	res["clean"], res["fetch_error"] = st.Clean() && fetchErr == "", fetchErr
	if a.opts().Output == "json" {
		return a.writeJSON(res)
	}
	var warn []string
	if st.Uncommitted {
		warn = append(warn, "has uncommitted changes")
	}
	if st.Ahead > 0 {
		warn = append(warn, fmt.Sprintf("has %d unpushed commit(s)", st.Ahead))
	}
	if st.Behind > 0 {
		warn = append(warn, fmt.Sprintf("is %d commit(s) behind origin (unpulled)", st.Behind))
	}
	if len(warn) == 0 {
		if fetchErr == "" {
			a.printer().Success("Repository is up to date")
		}
		return nil
	}
	a.printer().Warn("Repository %s", strings.Join(warn, ", "))
	return nil
}
