# AGENTS.md

`gluekube-ssh`: the Go replacement of the codespace's `gluekube_ssh` (bash menu
`.devcontainer/tools/gluekube_ssh.sh`, Python helper `.devcontainer/libexec/gluekube_ssh/bootstrap.py`
in GlueOps/codespaces). It follows the same pattern as GlueOps/captain-utils: copy its
conventions before inventing new ones. README has the command table and the porting status.

## Layout

- `main.go`: sets `version`/`commit` (ldflags) and calls `internal/cmd`.
- `internal/cmd`: cobra tree + viper (flag > env > default). One file per area. `App.confirm` is
  the one confirm path every mutating command uses. `App.Prompt` is the seam tests replace.
- `internal/ui`: output and prompts. Data to stdout, status to stderr; colour only on a terminal.
  `ui.Confirm` honours `--yes` and fails fast without a terminal. `ui.Script` is the test prompter.
- `internal/config`: the profiles file (`~/.config/autoglue-ssh/config.json`, bash-compatible shape), atomic 0600 saves.
- `internal/autoglue`: hand-written client of the AutoGlue API: only the fields the bash script read with jq,
  HTTP status checked, redirects never followed (the API key is a custom header). `Resolve` finds a cluster by
  FQDN (the name's org first, then the rest). We do not use GlueOps/autoglue-sdk-go: it has no admin actions or
  cluster runs endpoints, and its generated models are strict about fields we do not need.
- `App.run` wraps every command body: it checks `-o`, and under `-o json` prints any error as `{"error": ...}`.

- `internal/sshx`: the `ssh` argv (`Args`: ProxyCommand through the bastion, never `-A`, addresses checked by
  `CheckAddr`), the in-process key `Agent` on a private socket, and the `Runner` seam (tests replace it).
- `internal/kube`: kubeconfig rewrite (yaml.v3 nodes, not client-go), `Ours` (is this file one we wrote),
  atomic 0600 write, backup.
- `internal/forward`: detached forwards' state file and logs, local port check, `/proc` lookups, `Stop`
  (SIGTERM then SIGKILL, never sudo). A pid is signalled only if `IsForward` says it is an `ssh -L` for that port.
- `internal/repo`: the GitHub org of a captain repo (by the endpoint's host), what a safe repo name is, and
  `ParseStatus` of `git status --porcelain --branch` (ahead and behind read separately; tested against real git).
- `internal/cmd/actions.go`, `runs.go`, `clone.go`: `action`, `run`, `clone`. `pollRun` is the one wait loop; `reportRun`
  turns how a wait went into the exit status and the one JSON object. `clone` shells out to `gh` and `git` (their logins
  and config are the user's), through `App.Gh`/`App.Git`.
- `internal/cmd/menu.go`: the interactive menu. Items run commands through `App.child()` (`m.item`), lists come from
  their `-o json` form (`m.query`): never reach into the commands' internals from here. `ui.Prompter` has `Choose`,
  `Input`, `Password`, `Confirm`, `Pause`; tests use `ui.Script`, whose answers must be real options (or `ui.Back`).
- `internal/cmd/access.go`: `openSession` (resolve, choose node, start agent, load keys) is the one way into a
  cluster. `ProcOps` and `App.Runner` are the seams for other processes and for ssh.

- `internal/ansible`: the Ansible shell. `Build` makes the inventory/ssh config/key list from a cluster (and
  refuses hostile input), `Spec.DockerArgs` the `docker run` argv, `bootstrap.py` (embedded) runs in the container.
  `Image` is the pin (by hand; `ansible image` prints it, and GlueOps/codespaces' `developer-setup.sh` reads it to pre-pull the image once the swap to this binary has landed).
  `bootstrap.py` is the bash script's, plus `GLUEKUBE_BANNER=none`; its tests run it with python3 + bash against a
  mock API (`bootstrap_test.go`), and `realimage_test.go` boots the real image (`GLUEKUBE_TEST_DOCKER=1`).

## Rules

- Exit codes: 0 done, 1 failed, 2 usage error (anything cobra rejects before a command runs, or
  `ui.ErrUsage`), 3 declined (`ui.ErrDeclined`), 130 interrupted (Ctrl-C or SIGTERM). Flows return
  those sentinels; `Execute` maps them.
- `-o json` prints exactly one JSON object on stdout; status and progress go to stderr. A failure
  or a declined confirm still prints the object with `error` set. Lists are `[]`, never `null`.
  A command line cobra rejects still answers `{"error": ...}` when `-o json` was asked for.
- Only the explicit `--yes` / `-y` flag approves a confirmation: no environment variable
  (`GLUEKUBE_SSH_YES` or any other) may. A test enforces it.
- Never prompt without a terminal: fail with a usage error that says to pass `--yes`.
- Do not touch the user's ssh-agent (the bash script ran `ssh-add -D`; this tool must not). Every ssh gets
  `IdentityAgent=<private socket>` and `SSH_AUTH_SOCK` set to it; never `-A` or `ForwardAgent`.
- Private keys exist only in the private agent's memory: never written to disk, logged, printed or put in an
  error (`autoglue.Secret` prints as `[redacted]`). `noSecrets` in the tests checks outputs for key text.
- Never kill or overwrite what we did not make without a confirm: a port holder needs a yes (SIGTERM, then
  SIGKILL, no sudo); a kubeconfig that `kube.Ours` does not recognise needs a yes and is backed up.
- The Ansible shell never gets private keys from this process: the container fetches them (with the API key,
  passed by name, never in argv). Anything that reaches the inventory, the ssh config, the prompt or a URL path in
  the bootstrap is checked first (`Build`); keep it that way when adding fields.
- `action run` is the one call that changes a cluster through AutoGlue: it goes through `a.confirm` and never
  runs on a guessed action (id, then label; ambiguity is an error). A run is a success only if its status is
  `succeeded`. Anything that waits must have a way out (`--timeout`, the context) and a test that fails, not hangs
  (`env.runWait`).
- `clone` never changes an existing checkout (fetch and status only), and repo, org and directory are validated or made
  absolute before they reach `gh` or `git`.
- Every terminal form reads from a **fresh `/dev/tty`** (`TTY.input`), never from stdin's shared open file description.
  Each form is its own bubbletea program and leaves an input reader registered; from the third form on one of them
  swallowed about 1 key in 12 (measured in a minimal program too, so it is the library, not this code). A change to
  how forms get their input needs `python3 hack/menu-pty-test.py` (it runs 16 forms in a session) before it ships.
- A detached forward is stopped only after `IsForward` confirms the recorded pid is still our ssh.
- Do not log or print API keys or private keys (a test checks that no command's output holds one). Config files
  are written 0600. A key is read from stdin or a hidden prompt, never a flag or an environment variable.
- A command never picks a profile on its own when there are several: `--profile` is required then.
- CI: gofmt, `go mod tidy` diff, vet, build, `go test -race`. Actions pinned by SHA.
- Conventional Commits, release-please friendly. The first release is `1.0.0`: land it with a
  `Release-As: 1.0.0` commit footer.

Scripted use (which commands change things and what each needs without a terminal) goes in README
"Scripting and agents": keep it in step with the commands.

## Decisions

- Host-key checking stays off for node ssh (`StrictHostKeyChecking=no`, `UserKnownHostsFile=/dev/null`),
  as in the bash script. Do not change it without asking.
- The profile file stays `~/.config/autoglue-ssh/config.json` with the same shape, because the
  codespace's `cde-init.sh` writes it.
- Usage errors exit 2 (the bash script exited 1): deliberate, listed in README "Changes from gluekube_ssh".
