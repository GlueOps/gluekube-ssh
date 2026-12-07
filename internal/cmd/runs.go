package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
)

// statusIcon is the symbol of a run's status.
func statusIcon(status string) string {
	switch strings.ToLower(status) {
	case "succeeded":
		return "✓"
	case "running", "queued":
		return "⏳"
	case "failed":
		return "✗"
	}
	return "•"
}

func missing(ts string) bool { return ts == "" || ts == "null" || ts == "N/A" }

// fmtTime is an API timestamp as "2026-01-11 09:44 UTC"; what cannot be read is shown as it is.
func fmtTime(ts string) string {
	if missing(ts) {
		return "N/A"
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// relTime is how long ago (or from now) a timestamp is: "45s ago", "5m ago", "3h ago", "2d ago".
func relTime(ts string, now time.Time) string {
	if missing(ts) {
		return "N/A"
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return "unknown"
	}
	d := now.Sub(t)
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func (a *App) when(ts string) string {
	if missing(ts) {
		return "N/A"
	}
	return fmt.Sprintf("%s (%s)", fmtTime(ts), relTime(ts, a.Now()))
}

func (a *App) runsCmd() *cobra.Command {
	c := &cobra.Command{Use: "run", Short: "Runs of actions on a cluster"}
	c.AddCommand(a.runListCmd(), a.runShowCmd())
	return c
}

func (a *App) runListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list <cluster-fqdn>",
		Short:   "List a cluster's runs",
		Example: `  gluekube-ssh run list nonprod.foobar.onglueops.com --profile nonprod -o json`,
		Args:    cobra.ExactArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, err := clusterArg(args)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, _, res, err := a.resolve(ctx, fqdn)
			if err != nil {
				return err
			}
			runs, err := cl.Runs(ctx, res.Org.ID, res.Cluster.ID)
			if err != nil {
				return err
			}
			out := make([]runOut, 0, len(runs))
			rows := make([][]string, 0, len(runs))
			for _, r := range runs {
				out = append(out, runView(r))
				rows = append(rows, []string{statusIcon(string(r.Status)) + " " + string(r.Status), string(r.Action), a.when(string(r.CreatedAt)), string(r.ID)})
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"cluster": res.Cluster.Name, "org": res.Org.Name, "runs": out})
			}
			if len(rows) == 0 {
				a.printer().Note("no cluster runs found")
				return nil
			}
			a.table([]string{"STATUS", "ACTION", "CREATED", "ID"}, rows)
			return nil
		}),
	}
}

func (a *App) runShowCmd() *cobra.Command {
	var w waitFlags
	c := &cobra.Command{
		Use:   "show <cluster-fqdn> <run-id>",
		Short: "Show a run; with --wait, wait for it to end",
		Long: `Show one run: status, error, and when it was created, updated and finished. Without --wait that is all,
whatever the run's status (exit 0). With --wait it waits until the run is no longer queued or running (polling
every 3 seconds), prints it, and exits 1 unless it succeeded. -o json prints {cluster, org, run, error}.`,
		Example: `  gluekube-ssh run show nonprod.foobar.onglueops.com 0f3c... --profile nonprod --wait -o json`,
		Args:    cobra.ExactArgs(2),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, err := clusterArg(args[:1])
			if err != nil {
				return err
			}
			if err := w.check(); err != nil {
				return err
			}
			id := strings.TrimSpace(args[1])
			if id == "" {
				return usage("run id is empty")
			}
			ctx := cmd.Context()
			cl, _, res, err := a.resolve(ctx, fqdn)
			if err != nil {
				return err
			}
			run, err := cl.Run(ctx, res.Org.ID, res.Cluster.ID, id)
			if err != nil {
				return err
			}
			base := map[string]any{"cluster": res.Cluster.Name, "org": res.Org.Name}
			if !w.wait {
				if a.opts().Output == "json" {
					base["run"], base["error"] = runView(run), ""
					return a.writeJSON(base)
				}
				a.printRun(run)
				return nil
			}
			final, werr := a.pollRun(ctx, cl, res.Org.ID, res.Cluster.ID, run, w.timeout)
			return a.reportRun(base, final, werr)
		}),
	}
	addWaitFlags(c, &w)
	return c
}

// pollRun looks at a run every PollInterval (3s) while it is queued or running, until it is not,
// the timeout is over (0: no limit) or the command is interrupted. It returns the last run it saw.
// A status change is noted on stderr.
func (a *App) pollRun(ctx context.Context, cl *autoglue.Client, orgID, clusterID string, run autoglue.Run, timeout time.Duration) (autoglue.Run, error) {
	interval := a.PollInterval
	if interval == 0 {
		interval = 3 * time.Second
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	last := string(run.Status)
	a.printer().Note("Run %s: %s", run.ID, run.Status)
	for run.Active() {
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return run, fmt.Errorf("run %s is still %s after %s", run.ID, run.Status, timeout)
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-time.After(interval):
		}
		next, err := cl.Run(ctx, orgID, clusterID, string(run.ID))
		if err != nil {
			return run, err
		}
		run = next
		if string(run.Status) != last {
			last = string(run.Status)
			a.printer().Note("Run %s: %s", run.ID, run.Status)
		}
	}
	return run, nil
}

// runFailure is why a run that is no longer going did not succeed ("" if it did).
func runFailure(r autoglue.Run) error {
	if strings.EqualFold(string(r.Status), "succeeded") {
		return nil
	}
	msg := fmt.Sprintf("the run ended with status %q", r.Status)
	if r.Error != "" {
		msg += ": " + string(r.Error)
	}
	return errors.New(msg)
}

// reportRun prints a run that was waited for and turns how the wait went into the exit status:
// 0 for a run that succeeded, 1 for one that did not, for a wait that timed out or failed, and
// 130 when interrupted. With -o json it prints one object, the failure in "error".
func (a *App) reportRun(base map[string]any, run autoglue.Run, waitErr error) error {
	if errors.Is(waitErr, context.Canceled) {
		// The run was started and goes on without us: a script needs its id. Print the object
		// (its status is the last one seen) and exit 130.
		if a.opts().Output == "json" && run.ID != "" {
			base["run"] = runView(run)
			base["error"] = "interrupted: the run continues on the server"
			if err := a.writeJSON(base); err != nil {
				return err
			}
			return &ExitError{Code: 130, Err: waitErr, Silent: true}
		}
		return waitErr
	}
	failure := waitErr
	if failure == nil {
		failure = runFailure(run)
	}
	if a.opts().Output != "json" {
		a.printRun(run)
		return failure
	}
	base["run"] = runView(run)
	base["error"] = ""
	if failure != nil {
		base["error"] = failure.Error()
	}
	if err := a.writeJSON(base); err != nil {
		return err
	}
	if failure != nil {
		return &ExitError{Code: 1, Err: failure, Silent: true}
	}
	return nil
}

// printRun is the text form of a run, as the bash script's detail view had it.
func (a *App) printRun(r autoglue.Run) {
	field := func(v autoglue.Text, or string) string {
		if v == "" {
			return or
		}
		return string(v)
	}
	fmt.Fprintf(a.Out, "ID: %s\nAction: %s\n", field(r.ID, "N/A"), field(r.Action, "N/A"))
	fmt.Fprintf(a.Out, "Status: %s %s\n", statusIcon(string(r.Status)), field(r.Status, "N/A"))
	fmt.Fprintf(a.Out, "Created: %s\nUpdated: %s\nFinished: %s\n", a.when(string(r.CreatedAt)), a.when(string(r.UpdatedAt)), a.when(string(r.FinishedAt)))
	if !missing(string(r.Error)) {
		fmt.Fprintf(a.Out, "\nError:\n%s\n", r.Error)
	}
}
