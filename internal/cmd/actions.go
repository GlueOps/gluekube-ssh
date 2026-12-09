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

// actionOut and runOut are what -o json prints for an action and a run. A missing value is "".
type actionOut struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

type runOut struct {
	ID         string `json:"id"`
	Action     string `json:"action"`
	Status     string `json:"status"`
	Error      string `json:"error"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	FinishedAt string `json:"finished_at"`
}

func runView(r autoglue.Run) runOut {
	return runOut{string(r.ID), string(r.Action), string(r.Status), string(r.Error), string(r.CreatedAt), string(r.UpdatedAt), string(r.FinishedAt)}
}

func actionViews(actions []autoglue.Action) []actionOut {
	out := make([]actionOut, 0, len(actions))
	for _, a := range actions {
		out = append(out, actionOut{string(a.ID), string(a.Label), string(a.Description)})
	}
	return out
}

func (a *App) actionCmd() *cobra.Command {
	c := &cobra.Command{Use: "action", Short: "Actions that can be run on a cluster"}
	c.AddCommand(a.actionListCmd(), a.actionRunCmd())
	return c
}

// actionOrg is the org the actions are listed in: the one of the cluster named, else --org, else
// the only org there is. An org is never guessed among several.
func (a *App) actionOrg(ctx context.Context, fqdn string) (*autoglue.Client, autoglue.Org, error) {
	if fqdn != "" {
		cl, _, res, err := a.resolve(ctx, fqdn)
		if err != nil {
			return nil, autoglue.Org{}, err
		}
		return cl, res.Org, nil
	}
	cl, _, err := a.client()
	if err != nil {
		return nil, autoglue.Org{}, err
	}
	orgs, err := cl.Orgs(ctx)
	if err != nil {
		return nil, autoglue.Org{}, err
	}
	if want := a.opts().Org; want != "" {
		if orgs, err = autoglue.SelectOrgs(orgs, want); err != nil {
			return nil, autoglue.Org{}, err
		}
	}
	switch len(orgs) {
	case 1:
		return cl, orgs[0], nil
	case 0:
		return nil, autoglue.Org{}, errors.New("no organizations found (check the profile's API key and endpoint)")
	}
	names := make([]string, 0, len(orgs))
	for _, o := range orgs {
		names = append(names, o.Name)
	}
	return nil, autoglue.Org{}, usage("--org is required, or name a cluster (one of: %s)", strings.Join(names, ", "))
}

func (a *App) actionListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list [cluster-fqdn]",
		Short: "List the actions that can be run on a cluster",
		Long: `List the actions (id, label, description). The actions are read in an org: the cluster's if one is
named, else --org, else the only org the profile can see.`,
		Example: `  gluekube-ssh action list nonprod.foobar.onglueops.com --profile nonprod -o json`,
		Args:    cobra.MaximumNArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn := ""
			if len(args) == 1 {
				var err error
				if fqdn, err = clusterArg(args); err != nil {
					return err
				}
			}
			ctx := cmd.Context()
			cl, org, err := a.actionOrg(ctx, fqdn)
			if err != nil {
				return err
			}
			actions, err := cl.Actions(ctx, org.ID)
			if err != nil {
				return err
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"org": org.Name, "actions": actionViews(actions)})
			}
			rows := make([][]string, 0, len(actions))
			for _, x := range actions {
				rows = append(rows, []string{string(x.Label), dash(string(x.Description)), string(x.ID)})
			}
			a.table([]string{"ACTION", "DESCRIPTION", "ID"}, rows)
			return nil
		}),
	}
}

// pickAction finds the action a person or script means: by id, else by label (exactly, then
// ignoring case). More than one is ambiguous, none is an error that lists what there is.
func pickAction(actions []autoglue.Action, want string) (autoglue.Action, error) {
	for _, x := range actions {
		if string(x.ID) == want {
			return x, nil
		}
	}
	for _, match := range []func(a, b string) bool{func(a, b string) bool { return a == b }, strings.EqualFold} {
		var found []autoglue.Action
		for _, x := range actions {
			if match(string(x.Label), want) {
				found = append(found, x)
			}
		}
		switch len(found) {
		case 1:
			return found[0], nil
		case 0:
		default:
			ids := make([]string, 0, len(found))
			for _, x := range found {
				ids = append(ids, string(x.ID))
			}
			return autoglue.Action{}, fmt.Errorf("%d actions are called %q: use the id (%s)", len(found), want, strings.Join(ids, ", "))
		}
	}
	have := make([]string, 0, len(actions))
	for _, x := range actions {
		have = append(have, fmt.Sprintf("%s (%s)", x.Label, x.ID))
	}
	if len(have) == 0 {
		return autoglue.Action{}, errors.New("no actions available")
	}
	return autoglue.Action{}, fmt.Errorf("no action %q; available: %s", want, strings.Join(have, ", "))
}

type waitFlags struct {
	wait    bool
	timeout time.Duration
}

func addWaitFlags(c *cobra.Command, w *waitFlags) {
	c.Flags().BoolVar(&w.wait, "wait", false, "wait until the run is no longer queued or running; exit 1 unless it succeeded")
	c.Flags().DurationVar(&w.timeout, "timeout", 30*time.Minute, "with --wait: how long to wait (0 for no limit)")
}

func (w waitFlags) check() error {
	if w.timeout < 0 {
		return usage("--timeout must not be negative")
	}
	return nil
}

func (a *App) actionRunCmd() *cobra.Command {
	var w waitFlags
	c := &cobra.Command{
		Use:   "run <cluster-fqdn> <action>",
		Short: "Run an action on a cluster (asks first; --yes without a terminal)",
		Long: `Queue a run of an action on a cluster. <action> is an id or a label (see ` + "`action list`" + `). It asks first,
and without a terminal needs --yes: pass it only after the person approved this action on this cluster.

Without --wait it returns when the run is queued; follow it with ` + "`run show <cluster> <run-id> --wait`" + `. With --wait
it waits for the end and exits 1 unless the run succeeded. -o json prints
{cluster, org, action, run, error}.`,
		Example: `  gluekube-ssh action run nonprod.foobar.onglueops.com "Upgrade Kubernetes" --profile nonprod --yes --wait -o json`,
		Args:    cobra.ExactArgs(2),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			fqdn, err := clusterArg(args[:1])
			if err != nil {
				return err
			}
			if err := w.check(); err != nil {
				return err
			}
			want := strings.TrimSpace(args[1])
			if want == "" {
				return usage("action is empty")
			}
			ctx := cmd.Context()
			cl, _, res, err := a.resolve(ctx, fqdn)
			if err != nil {
				return err
			}
			actions, err := cl.Actions(ctx, res.Org.ID)
			if err != nil {
				return err
			}
			act, err := pickAction(actions, want)
			if err != nil {
				return err
			}
			if err := a.confirm(fmt.Sprintf("Run action %q on cluster %s?", act.Label, res.Cluster.Name)); err != nil {
				return err
			}
			a.printer().Info("Triggering cluster run...")
			run, err := cl.StartRun(ctx, res.Org.ID, res.Cluster.ID, string(act.ID))
			if err != nil {
				return err
			}
			base := map[string]any{
				"cluster": res.Cluster.Name, "org": res.Org.Name,
				"action": actionOut{string(act.ID), string(act.Label), string(act.Description)},
			}
			if !w.wait {
				if a.opts().Output == "json" {
					base["run"], base["error"] = runView(run), ""
					return a.writeJSON(base)
				}
				a.printer().Success("Cluster run created: %s (%s)", run.ID, run.Status)
				if !a.inMenu {
					a.printer().Note("Follow it with: gluekube-ssh run show %s %s --wait%s", fqdn, run.ID, a.scopeFlags())
				}
				return nil
			}
			final, werr := a.pollRun(ctx, cl, res.Org.ID, res.Cluster.ID, run, w.timeout)
			return a.reportRun(base, final, werr)
		}),
	}
	addWaitFlags(c, &w)
	return c
}
