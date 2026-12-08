package cmd

import (
	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/forward"
)

func addAccessFlags(c *cobra.Command, f *accessFlags, withKubeconfig, withDetach bool) {
	c.Flags().StringVar(&f.node, "node", "", "hostname of the master to use (default: the first master)")
	c.Flags().IntVar(&f.localPort, "local-port", forward.RemotePort, "local port of the forward (the kubeconfig points at it)")
	if withKubeconfig {
		c.Flags().StringVar(&f.kubeconfig, "kubeconfig", "", "kubeconfig to write (default: ~/.kube/config)")
	}
	if withDetach {
		c.Flags().BoolVar(&f.detach, "detach", false, "leave the forward running in the background and return (needed for -o json)")
	}
}

func (a *App) kubeconfigCmd() *cobra.Command {
	var f accessFlags
	c := &cobra.Command{
		Use:   "kubeconfig <cluster-fqdn>",
		Short: "Fetch the cluster's kubeconfig, pointed at a local port forward",
		Long: `Fetch /etc/kubernetes/admin.conf from a master through the bastion and write it to
~/.kube/config (or --kubeconfig), with its server set to https://127.0.0.1:<local-port>. Nothing is
written if the answer is not a kubeconfig, and the write is atomic (mode 0600).

A file there that gluekube-ssh did not write (your own kubeconfig) is replaced only after a yes
(--yes without a terminal), and a copy is kept next to it as config.bak-<time>. A file an earlier
run of this tool wrote is replaced without asking.

Reach the API server with ` + "`gluekube-ssh port-forward`" + ` or ` + "`gluekube-ssh kubectl`" + `.`,
		Example: `  gluekube-ssh kubeconfig nonprod.foobar.onglueops.com --profile nonprod`,
		Args:    cobra.ExactArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, err := clusterArg(args)
			if err != nil {
				return err
			}
			if err := checkPort(f.localPort); err != nil {
				return err
			}
			path, needBackup, err := a.kubeconfigTarget(f.kubeconfig)
			if err != nil {
				return err
			}
			s, err := a.openSession(cmd.Context(), fqdn, pick{node: f.node})
			if err != nil {
				return err
			}
			defer s.Close()
			data, server, err := a.fetchKubeconfig(cmd.Context(), s, f.localPort)
			if err != nil {
				return err
			}
			backup, err := a.saveKubeconfig(path, data, needBackup)
			if err != nil {
				return err
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{
					"cluster": s.res.Cluster.Name, "org": s.res.Org.Name, "node": s.target(),
					"kubeconfig": path, "server": server, "backup": backup,
				})
			}
			a.printer().Success("Kubeconfig saved to %s (server -> %s)", path, server)
			if backup != "" {
				a.printer().Note("The previous file is kept as %s", backup)
			}
			if !a.inMenu {
				a.printer().Note("Reach the API with: gluekube-ssh port-forward %s --local-port %d%s", fqdn, f.localPort, a.scopeFlags())
			}
			return nil
		}),
	}
	addAccessFlags(c, &f, true, false)
	return c
}

func (a *App) kubectlCmd() *cobra.Command {
	var f accessFlags
	c := &cobra.Command{
		Use:   "kubectl <cluster-fqdn>",
		Short: "Fresh kubeconfig + port forward to the cluster's API server (quick connect)",
		Long: `Quick connect: fetch a fresh kubeconfig from a master (as ` + "`kubeconfig`" + `) and forward
localhost:<local-port> to that master's API server through the bastion. In the foreground it holds
the forward until Ctrl+C (which ends it normally, exit 0), so use kubectl from another terminal.

--detach starts the forward in the background and returns once it accepts connections, which is
what a script or an agent wants; -o json requires it and prints
{cluster, org, node, kubeconfig, server, local_port, pid, log, backup}. End it with
` + "`gluekube-ssh port-forward stop`" + `.

If the local port is held by another process, that process is named and stopped only after a yes
(--yes without a terminal): SIGTERM, then SIGKILL, never sudo. --local-port avoids it.`,
		Example: `  gluekube-ssh kubectl nonprod.foobar.onglueops.com --profile nonprod
  gluekube-ssh kubectl nonprod.foobar.onglueops.com --profile nonprod --detach -o json`,
		Args: cobra.ExactArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, err := clusterArg(args)
			if err != nil {
				return err
			}
			if err := checkPort(f.localPort); err != nil {
				return err
			}
			json := a.opts().Output == "json"
			if json && !f.detach {
				return usage("a foreground forward has no JSON form: add --detach for -o json")
			}
			path, needBackup, err := a.kubeconfigTarget(f.kubeconfig)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			s, err := a.openSession(ctx, fqdn, pick{node: f.node})
			if err != nil {
				return err
			}
			defer s.Close()
			data, server, err := a.fetchKubeconfig(ctx, s, f.localPort)
			if err != nil {
				return err
			}
			// only now: an unknown cluster or a failed fetch must not cost the forward that holds the port
			if err := a.ensureLocalPort(f.localPort); err != nil {
				return err
			}
			backup, err := a.saveKubeconfig(path, data, needBackup)
			if err != nil {
				return err
			}
			a.printer().Success("Fresh kubeconfig saved to %s (server -> %s)", path, server)
			if backup != "" {
				a.printer().Note("The previous file is kept as %s", backup)
			}
			if !f.detach {
				return a.runForward(ctx, s, f.localPort)
			}
			e, err := a.startForward(ctx, s, f.localPort)
			if err != nil {
				return err
			}
			if json {
				return a.writeJSON(map[string]any{
					"cluster": s.res.Cluster.Name, "org": s.res.Org.Name, "node": e.Node,
					"kubeconfig": path, "server": server, "local_port": e.LocalPort, "pid": e.PID, "log": e.Log, "backup": backup,
				})
			}
			stopHint := ""
			if !a.inMenu {
				stopHint = ". Stop it with: gluekube-ssh port-forward stop"
			}
			a.printer().Success("Port forward running (pid %d): localhost:%d -> %s:%d%s", e.PID, e.LocalPort, e.Node, forward.RemotePort, stopHint)
			return nil
		}),
	}
	addAccessFlags(c, &f, true, true)
	return c
}
