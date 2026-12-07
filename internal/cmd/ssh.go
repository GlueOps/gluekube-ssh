package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/sshx"
)

// splitDash splits `<cluster> -- command...` into the cluster and the remote command.
func splitDash(cmd *cobra.Command, args []string) (cluster string, remote []string, err error) {
	dash := cmd.ArgsLenAtDash()
	switch {
	case dash < 0 && len(args) != 1:
		return "", nil, usage("one cluster name, then the command to run after `--` (got %d arguments before it)", len(args))
	case dash >= 0 && dash != 1:
		return "", nil, usage("exactly one cluster name must come before `--` (got %d)", dash)
	}
	if cluster, err = clusterArg(args); err != nil {
		return "", nil, err
	}
	if dash >= 0 {
		remote = args[1:]
	}
	return cluster, remote, nil
}

func (a *App) sshCmd() *cobra.Command {
	var node string
	var bastion, tty bool
	c := &cobra.Command{
		Use:   "ssh <cluster-fqdn> [-- command...]",
		Short: "SSH to a node of a cluster through its bastion, or run a command there",
		Long: `Open a shell on a node, or run a command there, through the cluster's bastion. The node is the
first master unless --node <hostname> names another; --bastion goes to the bastion itself.

The cluster's SSH keys are fetched from AutoGlue into a private agent that lives as long as this
command: your own ssh-agent is neither used nor changed, and nothing is forwarded to the bastion.

The words after -- are joined with spaces and parsed again by the remote shell: quote a command with
pipes or globs as one argument ('kubectl get nodes | wc -l').

With -o json a command after -- is required: its output is captured and printed as one object
{cluster, org, node, role, exit_code, stdout, stderr, truncated, error}. In text form the remote
command's output passes through. Either way a remote command that fails makes this one exit 1
(the remote status is exit_code); ssh itself failing to connect is exit 255 there.`,
		Example: `  gluekube-ssh ssh nonprod.foobar.onglueops.com --profile nonprod
  gluekube-ssh ssh nonprod.foobar.onglueops.com --profile nonprod --node m1 -- sudo crictl ps
  gluekube-ssh ssh nonprod.foobar.onglueops.com --profile nonprod -o json -- kubectl get nodes`,
		Args: cobra.MinimumNArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, remote, err := splitDash(cmd, args)
			if err != nil {
				return err
			}
			json := a.opts().Output == "json"
			switch {
			case node != "" && bastion:
				return usage("--node and --bastion are mutually exclusive")
			case json && len(remote) == 0:
				return usage("-o json needs a command to run: put it after `--`")
			case json && tty:
				return usage("--tty cannot be combined with -o json")
			}
			ctx := cmd.Context()
			s, err := a.openSession(ctx, fqdn, pick{node: node, bastion: bastion})
			if err != nil {
				return err
			}
			defer s.Close()

			var opts []string
			switch {
			case tty:
				opts = []string{"-t"}
			case len(remote) > 0:
				opts = sshx.BatchOpts // nothing is typed at it: fail rather than ask for a password
			}
			c, err := s.cmd(opts, remote)
			if err != nil {
				return err
			}
			if !json {
				c.Stdin, c.Stdout, c.Stderr = a.In, a.Out, a.Err
				a.printer().Note("Connecting to %s (%s) via the bastion...", s.target(), s.role())
				code, err := a.Runner.Run(ctx, c)
				if err != nil {
					return fmt.Errorf("run ssh: %w", err)
				}
				if ctx.Err() != nil {
					return ctx.Err() // interrupted: exit 130, not "could not connect"
				}
				return sshResult(code, len(remote) > 0)
			}

			out, errb := &limitBuffer{max: 4 << 20}, &limitBuffer{max: 1 << 20}
			c.Stdout, c.Stderr = out, errb
			code, err := a.Runner.Run(ctx, c)
			if err != nil {
				return fmt.Errorf("run ssh: %w", err)
			}
			if ctx.Err() != nil {
				return ctx.Err() // interrupted: exit 130, not "could not connect"
			}
			res := map[string]any{
				"cluster": s.res.Cluster.Name, "org": s.res.Org.Name, "node": s.target(), "role": s.role(),
				"exit_code": code, "stdout": out.String(), "stderr": errb.String(),
				"truncated": out.truncated || errb.truncated, "error": "",
			}
			failure := sshResult(code, true)
			if failure != nil {
				res["error"] = failure.Error()
			}
			if err := a.writeJSON(res); err != nil {
				return err
			}
			if failure != nil {
				return &ExitError{Code: 1, Err: failure, Silent: true}
			}
			return nil
		}),
	}
	c.Flags().StringVar(&node, "node", "", "hostname of the node (default: the first master)")
	c.Flags().BoolVar(&bastion, "bastion", false, "go to the bastion itself")
	c.Flags().BoolVarP(&tty, "tty", "t", false, "force a terminal on the remote side (for a command that needs one)")
	return c
}

// sshResult turns ssh's exit code into an error. A login shell's own exit status is not one
// (typing `exit 3` is not a failure); only ssh failing to connect (255) is. A remote command that
// fails is, and says its status.
func sshResult(code int, hadCommand bool) error {
	switch {
	case code == 0:
		return nil
	case code == 255:
		return fmt.Errorf("ssh could not connect (exit 255): is the bastion reachable and the key accepted?")
	case !hadCommand:
		return nil
	case code > 128:
		return fmt.Errorf("the remote command was ended by signal %d", code-128)
	default:
		return fmt.Errorf("the remote command exited with status %d", code)
	}
}
