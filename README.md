# gluekube-ssh

Reach GlueKube clusters through AutoGlue: ssh through the bastion, kubeconfig, port forward and the
Ansible shell. The Go replacement of the codespace's bash `gluekube_ssh`
(GlueOps/codespaces, `.devcontainer/tools/gluekube_ssh.sh`).

Status: **in progress**. `version`, `profile`, `org`, `cluster`, `ssh`, `kubeconfig`, `kubectl`, `port-forward`, `ansible`, `action`, `run`, `clone` and `menu` exist: every command of the bash script now has a replacement.

## Commands

Global flags: `--profile` (env `GLUEKUBE_SSH_PROFILE`), `--org` (env `GLUEKUBE_SSH_ORG`),
`-o text|json`, `--yes`/`-y`, `--no-color`.

| Command | Replaces | Status |
|---|---|---|
| `version` | new | done |
| `profile list / add / remove` | profile menu | done |
| `org list`, `cluster list`, `cluster show <fqdn>` | org/cluster/server menus | done |
| `ssh <fqdn> [--node <host> \| --bastion] [-- cmd...]` | "SSH to servers" | done |
| `kubeconfig <fqdn>` | "Setup ~/.kube/config" | done |
| `port-forward <fqdn> [--detach]`, `port-forward list`, `port-forward stop` | "Port forward" | done |
| `kubectl <fqdn> [--detach]` | quick connect / `--kubectl` | done |
| `ansible <fqdn> [-- cmd...]`, `ansible image` | Ansible shell / `--ansible` | done |
| `action list`, `action run`, `run list`, `run show` | cluster actions (trigger / view) | done |
| `clone <fqdn>` | clone repo | done |
| `menu [--local-port N]` | interactive mode | done |

## Profiles and reading clusters

```sh
echo "$KEY" | gluekube-ssh profile add nonprod --endpoint nonprod --api-key-stdin   # checks the key with GET /me
gluekube-ssh profile list                          # names and endpoints, never keys
gluekube-ssh org list --profile nonprod -o json
gluekube-ssh cluster list --profile nonprod -o json
gluekube-ssh cluster show nonprod.foobar.onglueops.com --profile nonprod -o json
```

- Profiles are in `~/.config/autoglue-ssh/config.json` (the bash script's file; written 0600).
  `--endpoint` is `prod`, `nonprod` or an https URL (http only to this machine). The API key comes from
  stdin or a hidden prompt, never from a flag or the environment.
- `--profile` (or `GLUEKUBE_SSH_PROFILE`) picks the profile. It may be left out only when the file has
  exactly one; with several the command stops and lists them, it never guesses prod vs nonprod.
- A cluster is found by its FQDN. The org the name points to (the name minus its first label) is searched
  first, then the others; `--org` limits the search to one org.
- JSON shapes: `profile list` `{"profiles":[{name,api_endpoint}]}`; `org list` `{"orgs":[{id,name}]}`;
  `cluster list` `{"clusters":[{name,id,org,org_id}],"errors":[...]}` (an org that cannot be read is skipped
  and named in `errors`, unless `--org` asked for it); `cluster show` `{name,id,status,org,org_id,bastion,nodes}`
  where `bastion` is an object or `null` and each server has `role,hostname,status,public_ip,private_ip,ssh_key_id`
  (`""` when the API has none).

## Reaching a cluster

```sh
gluekube-ssh ssh nonprod.foobar.onglueops.com --profile nonprod                       # shell on the first master
gluekube-ssh ssh nonprod.foobar.onglueops.com --profile nonprod -o json -- kubectl get nodes   # run a command, one JSON object back
gluekube-ssh kubectl nonprod.foobar.onglueops.com --profile nonprod                   # fresh ~/.kube/config + forward until Ctrl+C
gluekube-ssh kubectl nonprod.foobar.onglueops.com --profile nonprod --detach -o json  # same, in the background (agents)
gluekube-ssh port-forward list                                                        # detached forwards
gluekube-ssh port-forward stop                                                        # end them
```

- **Keys.** The bastion's and the node's SSH keys are fetched from AutoGlue into a private agent inside
  the process (a 0700 directory, removed when the command ends) and handed to `ssh` as `IdentityAgent`.
  Your own ssh-agent is neither read nor changed, nothing is forwarded to the bastion (bastions run with
  `AllowAgentForwarding no`), and keys never touch disk. A node is reached with a `ProxyCommand` through
  the bastion; the user is `cluster`; host-key checking is off (throwaway hosts), as before.
- **Target.** The first master, unless `--node <hostname>` (exact) or `--bastion`. A node's private address
  is used if it has one. Addresses from the API are checked before they reach a shell.
- **ssh.** `-- command...` runs it (no password prompt, no terminal; `--tty` adds one). With `-o json` the
  output is captured: `{cluster, org, node, role, exit_code, stdout, stderr, truncated, error}`. A remote
  command that fails makes `ssh` exit 1 (its status is `exit_code`); ssh not connecting is 255 there. In a
  login shell the shell's own exit status is not a failure.
- **kubeconfig / kubectl.** `/etc/kubernetes/admin.conf` is read from a master and its server set to
  `https://127.0.0.1:<--local-port, default 6443>`. Text that is not a kubeconfig is never written; the
  write is atomic, mode 0600. `$KUBECONFIG` is not read (see `--kubeconfig`). A file at the target that this tool did not write is replaced only after a yes
  (`--yes` without a terminal), and a copy is kept as `config.bak-<time>`; a file it wrote itself is
  replaced without asking.
- **Forwards.** The foreground forward ends with Ctrl+C / SIGTERM, which is success (exit 0); it has no JSON
  form. `--detach` starts `ssh -N -L` in its own session, returns when the port accepts connections (ssh has
  authenticated by then, so the key agent is already gone), records it, and prints
  `{cluster, org, node, kubeconfig, server, local_port, pid, log, backup}` (`port-forward`: without
  `kubeconfig`/`server`/`backup`). `port-forward stop [cluster] [--local-port N]` signals only a process that is
  still an `ssh` forwarding that port, so a reused pid is left alone. State is in
  `~/.local/state/gluekube-ssh/`.
- **Busy local port.** The bash script `kill -9`'d whatever held it. Now the holder (found through `/proc`)
  is named and stopped (SIGTERM, then SIGKILL, never sudo) only after a yes; one that cannot be identified
  is an error. `--local-port` picks another port.
- **The old command line** `--profile P --cluster FQDN --kubectl [--org O]` still works: it is rewritten to
  `kubectl FQDN --profile P [--org O]`. `--ansible` maps to `ansible`. A cluster file
  of someone else's is now asked about (see above), so a script that relied on silently replacing it needs `--yes`.

## The Ansible shell

```sh
gluekube-ssh ansible nonprod.foobar.onglueops.com --profile nonprod                          # interactive shell in the container
gluekube-ssh ansible nonprod.foobar.onglueops.com --profile nonprod -- ansible all -m raw -a uptime
gluekube-ssh ansible nonprod.foobar.onglueops.com --profile nonprod -o json -- "ansible workers -m raw -a 'df -h /'"
gluekube-ssh ansible image                                                                   # the pinned image, one line
```

A container of a pinned Ansible image (by digest) with the cluster's inventory (groups `bastions`,
`masters`, `workers`, ...; every node through the bastion), SSH config and keys. Needs docker.

- **Keys never pass through this command.** The container fetches them from AutoGlue itself with your API key,
  so they are not in the docker command line, `docker inspect` or a file on the host. The API key is passed by
  name (`-e AUTOGLUE_API_KEY`): docker reads it from its environment, so it is not in `ps`. The bootstrap removes
  it, the inventory and itself from the shell's environment before bash starts.
- **One shared SSH connection** to the bastion (pre-opened, kept 5 minutes), so a run does not trip sshd's
  `MaxStartups` or a per-source rate limit. `--no-mux` (or `GLUEKUBE_SSH_NO_MUX=1`) turns it off everywhere.
- **The inventory** drops a node whose address is missing or not address-shaped (`{{ lookup(...) }}` would run on
  the controller), groups roles case-insensitively, and keeps a node that calls itself `bastion` in
  `bastion_nodes` so it cannot hide the real bastion. A bastion address, cluster name or key id with odd characters
  is refused before docker starts.
- **`-- command`** runs it in the shell and the container exits. Like ssh the words are joined with spaces and
  parsed by the shell in the container; one string is a command line as typed. stdout is only the command's output
  (the banner is off; notes and warnings go to stderr). With `-o json`:
  `{cluster, org, image, exit_code, stdout, stderr, truncated, error}`. A command that fails is exit 1 (its status
  is `exit_code`); docker failing (exit 125) is always a failure. Piped commands work too, and their last status counts.
  An interactive session's own exit status is not a failure.
- **`/work`** is the current directory when it is under `/workspaces` (the only paths a CDE's docker daemon
  shares); anywhere else nothing is mounted and you are told.
- **The image** is `ansible.Image` in `internal/ansible/ansible.go`. Bump it by hand (nothing does it) and run the
  real-image test: `GLUEKUBE_TEST_DOCKER=1 go test ./internal/ansible -run RealImage -v` (docker, ~300 MB the first time).

## Cluster actions and the captain repository

```sh
gluekube-ssh action list nonprod.foobar.onglueops.com --profile nonprod
gluekube-ssh action run nonprod.foobar.onglueops.com "Upgrade Kubernetes" --profile nonprod --wait     # asks first
gluekube-ssh run list nonprod.foobar.onglueops.com --profile nonprod
gluekube-ssh run show nonprod.foobar.onglueops.com <run-id> --profile nonprod --wait -o json
gluekube-ssh clone nonprod.foobar.onglueops.com --profile nonprod
```

- **`action list [fqdn]`** reads the actions in the cluster's org (`--org` or the only org without a cluster; several
  orgs are never guessed). `{org, actions:[{id,label,description}]}`.
- **`action run <fqdn> <action>`** queues a run. `<action>` is an id or a label (exact, then ignoring case; two with one
  label are refused: use the id). **It asks first and needs `--yes` without a terminal**: pass it only after the person
  approved this action on this cluster. Without `--wait` it returns once the run is queued
  (`{cluster, org, action, run, error}`); follow it with `run show --wait`.
- **`--wait`** (on `action run` and `run show`, `--timeout` default 30m, `0` = no limit) polls every 3s while the run is
  `queued` or `running` and exits **0 only if it `succeeded`**; any other end, a timeout or an API failure is exit 1,
  still as one JSON object with the last run and the reason in `error`. Status changes go to stderr.
  `run show` without `--wait` is a query: a failed run is shown, exit 0.
- **`run list`** `{cluster, org, runs:[{id,action,status,error,created_at,updated_at,finished_at}]}` (a list has only some
  fields). Text shows `2026-01-11 09:44 UTC (1h ago)`; JSON keeps the API's timestamps.
- **`clone <fqdn>`** clones the repository named after the cluster with `gh` (its login is used) into `./<fqdn>` or
  `--dir`. The GitHub org is `production-captains` for the hosted `.com` API and `development-captains` otherwise
  (by the endpoint's host), or `--github-org`. If the directory is already a git repository nothing in it is changed: it
  is fetched and checked, and uncommitted changes, unpushed and unpulled commits are reported
  `{repo, dir, cloned, branch, upstream, clean, uncommitted, ahead, behind, fetch_error}`. Offline, the fetch error is
  reported and the local state still given. A directory that is not a repository is an error. Names that could be an
  option or a path are refused. The bash script's "open a shell in the repository" is for the menu, not here.

## The interactive menu

```sh
gluekube-ssh menu                    # profile manager, then organisation > cluster > what to do
gluekube-ssh menu --profile nonprod  # start from a saved profile
gluekube_ssh                         # the old name (a symlink to this binary) opens the menu too
```

The bash menu's flow and wording: profile manager (select, add, delete, quit), organisation, cluster, then quick connect,
SSH to servers, the Ansible shell, a port forward, the kubeconfig, cluster actions (trigger, view) and the captain
repository (clone, then open a shell in it). **Every item runs the command of the same name and every list is the
`-o json` form of one**, so the menu cannot drift from the commands, and each confirmation is asked once, by the
command that needs it. Esc or Ctrl-C goes back; Ctrl-C while an item runs stops that item and returns to the menu.

- The cluster list is AutoGlue's clusters plus the org's captain repositories that have none (`(repo only)`: they can
  only be cloned). Without `gh` (or logged out) it is AutoGlue's alone.
- A port forward started from the menu is stopped when you leave its menu, as before.
- `--local-port` sets the port of the forwards and kubeconfigs the menu makes (default 6443).
- It needs a terminal and has no `-o json`: scripts and agents use the commands. Run as `gluekube_ssh` with no
  arguments, or only `--profile <name>`, it opens the menu; under its own name no arguments is the help.

## Scripting and agents

- Always pass `-o json`: stdout is then one JSON object and nothing else (status goes to stderr);
  exit codes are unchanged. A failure or a declined confirmation still prints the object, with
  `error` set. Lists are always `[]`, never `null`.
- Exit codes: 0 done, 1 failed, 2 usage error, 3 declined, 130 interrupted.
- Read commands (`profile list`, `org list`, `cluster list|show`, `action list`, `run list`, `run show`) change nothing. `profile add` only writes the
  profiles file; `profile remove` asks first.
- `action run <fqdn> <action> --yes --wait -o json` is how an agent runs a cluster action and learns the result; exit 0
  means the run succeeded. Never pass `--yes` for an action the person did not approve for that cluster.
- `ssh -o json -- cmd` is how an agent runs something on a node. The words after `--` are joined with spaces and
  parsed again by the remote shell, so quote a command with pipes or globs as one argument:
  `ssh <fqdn> -o json -- 'kubectl get nodes | wc -l'`.
- `ansible <fqdn> -o json -- <ansible command>` runs one Ansible command in the container and returns its output as
  one object (`exit_code`, `stdout`, `stderr`); without `--` and without a terminal it reads commands from stdin.
- `clone <fqdn>` clones or fetches the captain repository (it never changes an existing checkout); `--dir` sets
  where. `--kubeconfig <path>` on `kubeconfig` and `kubectl` writes somewhere other than `~/.kube/config`
  (`$KUBECONFIG` is not read). `kubectl --detach -o json` is how it gets a
  working kubeconfig and API access; `port-forward stop` ends it. A command that can replace a file or stop a
  process asks first and needs `--yes` without a terminal: pass it only after the person approved that exact
  file or process.
- Without a terminal nothing prompts. A command that changes something fails with exit 2 unless
  `--yes` is given. Only the flag approves; no environment variable does. Pass `--yes` only after
  the person has approved the change.

## Build

```sh
CGO_ENABLED=0 go build -o bin/gluekube-ssh .
go test -race ./...
```

The interactive menu is checked through a real pseudo-terminal (the unit tests script the prompter and never reach
the terminal UI): `python3 hack/menu-pty-test.py` (after building `bin/gluekube-ssh`; needs python3 only).

Releases: release-please opens the release PR; a `v*` tag builds `gluekube-ssh_<version>_linux_{amd64,arm64}.tar.gz`
and `checksums.txt`, which the codespace image downloads at a pinned version.

## Changes from gluekube_ssh

Listed here as they land (usage errors exit 2 instead of 1; the user's ssh-agent is no longer wiped;
the config file is written 0600; API failures report the HTTP status).

- `profile add` refuses a name that already exists (bash appended a second, unselectable entry) and
  checks the key before saving.
- A cluster that is not found says which orgs could not be listed (bash hid API errors and said "not found").
- The menu's lists come from the same code as the commands; a captain repository with no cluster in AutoGlue is listed
  as `(repo only)` next to the clusters (bash showed one list or the other); a refused API key is held on screen.
- `GLUEKUBE_SSH_LIBEXEC` is gone: `bootstrap.py` is embedded in the binary.
- The Ansible shell can run a command and give its output back (`ansible <fqdn> -- ...`, `-o json`); the bash script
  could only open a shell, and its banner shared stdout with whatever you piped in.
- A key id or cluster name with odd characters is refused; one server with an odd field (a numeric address) is
  dropped from the inventory instead of failing the cluster.
- `git status` is read properly: a checkout that is both ahead and behind (`[ahead 1, behind 2]`) was reported as up to
  date by the bash pattern; it is not any more.
- The menu's run view shows the run once; choose Refresh to look again (bash refreshed it on its own).
- `action run --wait` and `run show --wait` replace watching the detail screen refresh; a failed run is exit 1.
- API failures in the actions and runs calls name the status and the API's message (bash showed "Unknown error").
- The user's ssh-agent is not used and not wiped: keys live in a private agent for one command.
- A busy local port is not `kill -9`'d unasked (see above); `--local-port` avoids it.
- `~/.kube/config` is replaced atomically, only with a validated kubeconfig, and a foreign one is asked about and kept as a copy.
- The kubeconfig server is rewritten in the YAML itself: `kubectl` does not have to be installed.
- A foreground forward that ends after running (a dropped connection) is exit 1, where bash said "closed".
- An http API endpoint to another machine is refused (the key is sent in a header), and redirects are not followed.
