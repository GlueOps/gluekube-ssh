package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/ansible"
	"github.com/glueops/gluekube-ssh/internal/sshx"
)

func (a *App) ansibleCmd() *cobra.Command {
	var noMux bool
	c := &cobra.Command{
		Use:   "ansible <cluster-fqdn> [-- command...]",
		Short: "Ansible shell for a cluster: a container with its inventory and keys",
		Long: `Start the Ansible shell: a container of a pinned Ansible image (` + "`gluekube-ssh ansible image`" + `) with the
cluster's inventory (groups bastions, masters, workers, ...), SSH config and keys, in bash. Every node
is reached through the bastion over one shared SSH connection. Needs docker.

The container fetches the SSH keys itself from AutoGlue with your API key: private keys never pass
through this command, the docker command line or ` + "`docker inspect`" + `. Your current directory is mounted
at /work when it is under /workspaces (the only paths a CDE's docker daemon shares).

Without a command it is the interactive shell (or reads commands from a pipe). With -- a command is
run in it and the container exits: like ssh, the words are joined with spaces and parsed by the shell
in the container, so quote for it or pass one string. The command's output is all that goes to
stdout; with -o json it is captured as one object
{cluster, org, image, exit_code, stdout, stderr, truncated, error}. A command that fails makes this
exit 1 (its status is exit_code). An interactive shell's own exit status is not a failure.

GLUEKUBE_SSH_NO_MUX=1 (or --no-mux) turns SSH multiplexing off: each fork dials the bastion
separately. Use it if a poisoned control socket makes every fork "UNREACHABLE".`,
		Example: `  gluekube-ssh ansible nonprod.foobar.onglueops.com --profile nonprod
  gluekube-ssh ansible nonprod.foobar.onglueops.com --profile nonprod -- ansible all -m raw -a uptime
  gluekube-ssh ansible nonprod.foobar.onglueops.com --profile nonprod -o json -- "ansible workers -m raw -a 'df -h /'"`,
		Args: cobra.MinimumNArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, remote, err := splitDash(cmd, args)
			if err != nil {
				return err
			}
			json := a.opts().Output == "json"
			if json && len(remote) == 0 {
				return usage("-o json needs a command to run: put it after `--`")
			}
			if _, err := a.LookPath("docker"); err != nil {
				return fmt.Errorf("docker is required for the Ansible shell, and was not found in PATH")
			}
			ctx := cmd.Context()
			cl, p, res, err := a.resolve(ctx, fqdn)
			if err != nil {
				return err
			}
			name := res.Cluster.Name
			if name == "" {
				name = fqdn
			}
			if a.v.GetBool("no-mux") || noMux {
				noMux = true
				a.printer().Warn("SSH multiplexing disabled (--no-mux): each fork dials the bastion separately")
			}
			spec, err := ansible.Build(res.Cluster, name, ansible.Options{NoMux: noMux})
			if err != nil {
				return err
			}

			// the host docker daemon only shares /workspaces with a CDE
			wd := a.WorkDir
			if wd == "" {
				wd, _ = os.Getwd()
			}
			mount := ansible.WorkDir(wd)
			if mount == "" {
				a.printer().Warn("%s is not under /workspaces - /work will not be mounted", wd)
			}
			// a terminal only for an interactive shell: a piped stdin still flows, without one
			tty := len(remote) == 0 && a.Prompt.Interactive()
			dargs, err := spec.DockerArgs(ansible.Run{Endpoint: cl.Endpoint(), OrgID: res.Org.ID, TTY: tty, WorkDir: mount, Quiet: len(remote) > 0})
			if err != nil {
				return err
			}
			c := sshx.Cmd{Args: dargs, Env: ansible.DockerEnv(os.Environ(), p.APIKey)}
			if len(remote) > 0 {
				c.Stdin = strings.NewReader(strings.Join(remote, " ") + "\n")
			} else {
				c.Stdin = a.In
			}
			a.printer().Info("Starting Ansible shell for %s (the image is pulled now only if it is not here yet)...", name)

			// what the shell's exit status means: a command's, or what a pipe's last command left
			hadCommand := len(remote) > 0 || !tty
			if !json {
				c.Stdout, c.Stderr = a.Out, a.Err
				code, err := a.Docker.Run(ctx, c)
				if err != nil {
					return fmt.Errorf("run docker: %w", err)
				}
				if ctx.Err() != nil {
					return ctx.Err() // interrupted: exit 130, not "could not connect"
				}
				return ansibleResult(code, hadCommand)
			}
			out, errb := &limitBuffer{max: 4 << 20}, &limitBuffer{max: 1 << 20}
			c.Stdout, c.Stderr = out, errb
			code, err := a.Docker.Run(ctx, c)
			if err != nil {
				return fmt.Errorf("run docker: %w", err)
			}
			if ctx.Err() != nil {
				return ctx.Err() // interrupted: exit 130, not "could not connect"
			}
			obj := map[string]any{
				"cluster": name, "org": res.Org.Name, "image": ansible.Image, "exit_code": code,
				"stdout": out.String(), "stderr": errb.String(), "truncated": out.truncated || errb.truncated, "error": "",
			}
			failure := ansibleResult(code, true)
			if failure != nil {
				obj["error"] = failure.Error()
			}
			if err := a.writeJSON(obj); err != nil {
				return err
			}
			if failure != nil {
				return &ExitError{Code: 1, Err: failure, Silent: true}
			}
			return nil
		}),
	}
	c.Flags().BoolVar(&noMux, "no-mux", false, "turn SSH multiplexing off (also GLUEKUBE_SSH_NO_MUX=1)")
	_ = a.v.BindPFlag("no-mux", c.Flags().Lookup("no-mux"))
	c.AddCommand(&cobra.Command{
		Use:   "image",
		Short: "Print the pinned Ansible image the shell runs",
		Long: `Print the Ansible image, pinned by digest, on one line. The VM golden image build pulls it ahead of time
so the first shell does not wait for the download.`,
		Args: cobra.NoArgs,
		RunE: a.run(func(*cobra.Command, []string) error {
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]string{"image": ansible.Image})
			}
			fmt.Fprintln(a.Out, ansible.Image)
			return nil
		}),
	})
	return c
}

// ansibleResult turns the container's exit status into an error. docker uses 125 for its own
// failures (the daemon, the image). The shell's status is a failure only when something was run
// (a command, or a pipe of them); an interactive session ending is not one.
func ansibleResult(code int, hadCommand bool) error {
	switch {
	case code == 0:
		return nil
	case code == 125:
		return fmt.Errorf("docker could not run the container (exit 125): is the docker daemon running, and can it pull the image?")
	case !hadCommand:
		return nil
	case code > 128:
		return fmt.Errorf("the command was ended by signal %d", code-128)
	default:
		return fmt.Errorf("the command exited with status %d", code)
	}
}
