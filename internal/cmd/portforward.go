package cmd

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/forward"
)

func (a *App) portForwardCmd() *cobra.Command {
	var f accessFlags
	c := &cobra.Command{
		Use:   "port-forward <cluster-fqdn>",
		Short: "Forward a local port to a master's API server through the bastion",
		Long: `Forward localhost:<local-port> to port 6443 of a master through the bastion, without touching any
kubeconfig (` + "`gluekube-ssh kubeconfig`" + ` writes one that points at the same port). In the foreground it
runs until Ctrl+C (exit 0). --detach starts it in the background and returns once it accepts
connections; -o json requires it and prints {cluster, org, node, local_port, pid, log}.

Detached forwards are recorded: see them with ` + "`port-forward list`" + ` and end them with ` + "`port-forward stop`" + `.
A local port held by another process is handled as in ` + "`gluekube-ssh kubectl`" + `.`,
		Example: `  gluekube-ssh port-forward nonprod.foobar.onglueops.com --profile nonprod --detach -o json
  gluekube-ssh port-forward stop`,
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
			ctx := cmd.Context()
			s, err := a.openSession(ctx, fqdn, pick{node: f.node})
			if err != nil {
				return err
			}
			defer s.Close()
			// only now: a typo in the cluster must not cost the forward that holds the port
			if err := a.ensureLocalPort(f.localPort); err != nil {
				return err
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
					"local_port": e.LocalPort, "pid": e.PID, "log": e.Log,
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
	addAccessFlags(c, &f, false, true)
	c.AddCommand(a.forwardListCmd(), a.forwardStopCmd())
	return c
}

// liveForwards loads the recorded forwards and drops (and forgets) the ones whose process is gone
// or is no longer an ssh forwarding that port, so a reused pid is never taken for ours.
func (a *App) liveForwards(st forward.Store) (live, stale []forward.Entry, err error) {
	all, err := st.Load()
	if err != nil {
		return nil, nil, err
	}
	live, stale = []forward.Entry{}, []forward.Entry{}
	for _, e := range all {
		if a.Procs.IsForward(e.PID, e.LocalPort) {
			live = append(live, e)
		} else {
			stale = append(stale, e)
		}
	}
	if len(stale) > 0 {
		if err := st.Save(live); err != nil {
			return nil, nil, err
		}
	}
	return live, stale, nil
}

func (a *App) forwardList(entries []forward.Entry) {
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, []string{fmt.Sprint(e.LocalPort), fmt.Sprint(e.PID), e.Cluster, e.Node, e.Started.Local().Format(time.DateTime)})
	}
	a.table([]string{"PORT", "PID", "CLUSTER", "NODE", "STARTED"}, rows)
}

func (a *App) forwardListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the detached port forwards that are still running",
		Args:  cobra.NoArgs,
		RunE: a.run(func(*cobra.Command, []string) error {
			st, err := a.forwardStore()
			if err != nil {
				return err
			}
			live, _, err := a.liveForwards(st)
			if err != nil {
				return err
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"forwards": live})
			}
			if len(live) == 0 {
				a.printer().Note("no detached port forwards are running")
				return nil
			}
			a.forwardList(live)
			return nil
		}),
	}
}

func (a *App) forwardStopCmd() *cobra.Command {
	var port int
	c := &cobra.Command{
		Use:   "stop [cluster-fqdn]",
		Short: "Stop detached port forwards started by gluekube-ssh",
		Long: `Stop the detached forwards this tool started: all of them, those of one cluster, and/or the one on
--local-port. A process is signalled only if it is still an ssh forwarding that port, so a recorded
pid that has been reused by something else is left alone. Output with -o json:
{stopped: [...], stale: [...]} (stale: recorded forwards that were already gone).`,
		Args: cobra.MaximumNArgs(1),
		RunE: a.run(func(_ *cobra.Command, args []string) error {
			st, err := a.forwardStore()
			if err != nil {
				return err
			}
			all, err := st.Load()
			if err != nil {
				return err
			}
			var cluster string
			if len(args) == 1 {
				if cluster, err = clusterArg(args); err != nil {
					return err
				}
			}
			stopped, stale, keep := []forward.Entry{}, []forward.Entry{}, []forward.Entry{}
			failed := false
			for _, e := range all {
				if (cluster != "" && e.Cluster != cluster) || (port != 0 && e.LocalPort != port) {
					keep = append(keep, e)
					continue
				}
				if !a.Procs.IsForward(e.PID, e.LocalPort) {
					stale = append(stale, e)
					continue
				}
				if err := a.Procs.Stop(e.PID); err != nil {
					// still running: keep it recorded, and stop the others before reporting
					keep = append(keep, e)
					failed = true
					a.printer().Error("stop pid %d (localhost:%d): %v", e.PID, e.LocalPort, err)
					continue
				}
				stopped = append(stopped, e)
			}
			if err := st.Save(keep); err != nil {
				return err
			}
			if a.opts().Output == "json" {
				if err := a.writeJSON(map[string]any{"stopped": stopped, "stale": stale}); err != nil {
					return err
				}
			} else {
				for _, e := range stopped {
					a.printer().Success("stopped the forward on localhost:%d (pid %d, %s)", e.LocalPort, e.PID, e.Cluster)
				}
				for _, e := range stale {
					a.printer().Note("localhost:%d (pid %d) was already gone", e.LocalPort, e.PID)
				}
				if len(stopped)+len(stale) == 0 {
					a.printer().Note("no matching detached port forwards")
				}
			}
			if failed {
				return &ExitError{Code: 1, Err: fmt.Errorf("some forwards could not be stopped"), Silent: a.opts().Output == "json"}
			}
			return nil
		}),
	}
	c.Flags().IntVar(&port, "local-port", 0, "only the forward on this local port")
	return c
}
