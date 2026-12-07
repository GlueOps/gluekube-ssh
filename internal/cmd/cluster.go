package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
)

func (a *App) orgCmd() *cobra.Command {
	c := &cobra.Command{Use: "org", Short: "AutoGlue organisations"}
	c.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the organisations the profile's API key can see",
		Args:  cobra.NoArgs,
		RunE: a.run(func(cmd *cobra.Command, _ []string) error {
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			orgs, err := cl.Orgs(cmd.Context())
			if err != nil {
				return err
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"orgs": orgs})
			}
			rows := make([][]string, 0, len(orgs))
			for _, o := range orgs {
				rows = append(rows, []string{o.Name, o.ID})
			}
			a.table([]string{"NAME", "ID"}, rows)
			return nil
		}),
	})
	return c
}

func (a *App) clusterCmd() *cobra.Command {
	c := &cobra.Command{Use: "cluster", Short: "AutoGlue clusters"}
	c.AddCommand(a.clusterListCmd(), a.clusterShowCmd())
	return c
}

// clusterListOut is a cluster in `cluster list -o json`.
type clusterListOut struct {
	Name  string `json:"name"`
	ID    string `json:"id"`
	Org   string `json:"org"`
	OrgID string `json:"org_id"`
}

func (a *App) clusterListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List clusters, in every org or in --org",
		Long: `List the clusters the profile's API key can see. With --org only that organisation is listed.
Without it, an organisation whose clusters cannot be read is skipped with a warning and named in
the "errors" list of the JSON, so one forbidden org does not hide the others.`,
		Args: cobra.NoArgs,
		RunE: a.run(func(cmd *cobra.Command, _ []string) error {
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			orgs, err := cl.Orgs(ctx)
			if err != nil {
				return err
			}
			filter := a.opts().Org
			if filter != "" {
				if orgs, err = autoglue.SelectOrgs(orgs, filter); err != nil {
					return err
				}
			}
			out := []clusterListOut{}
			errs := []string{}
			for _, o := range orgs {
				list, err := cl.Clusters(ctx, o.ID)
				if err != nil {
					if filter != "" {
						return err
					}
					msg := fmt.Sprintf("org %q: %v", o.Name, err)
					errs = append(errs, msg)
					a.printer().Warn("skipped %s", msg)
					continue
				}
				for _, c := range list {
					out = append(out, clusterListOut{Name: c.Name, ID: c.ID, Org: o.Name, OrgID: o.ID})
				}
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"clusters": out, "errors": errs})
			}
			rows := make([][]string, 0, len(out))
			for _, c := range out {
				rows = append(rows, []string{c.Name, c.Org, c.ID})
			}
			a.table([]string{"CLUSTER", "ORG", "ID"}, rows)
			return nil
		}),
	}
}

// serverOut is the bastion or a node in `cluster show -o json`; a missing value is "".
type serverOut struct {
	Role      string `json:"role"`
	Hostname  string `json:"hostname"`
	Status    string `json:"status"`
	PublicIP  string `json:"public_ip"`
	PrivateIP string `json:"private_ip"`
	SSHKeyID  string `json:"ssh_key_id"`
}

func serverOf(s autoglue.Server, role string) serverOut {
	if role == "" {
		role = s.Role
	}
	return serverOut{Role: role, Hostname: s.Hostname, Status: s.Status, PublicIP: s.PublicIP, PrivateIP: s.PrivateIP, SSHKeyID: s.SSHKeyID}
}

// clusterShowOut is `cluster show -o json`. bastion is null when the cluster has none.
type clusterShowOut struct {
	Name    string      `json:"name"`
	ID      string      `json:"id"`
	Status  string      `json:"status"`
	Org     string      `json:"org"`
	OrgID   string      `json:"org_id"`
	Bastion *serverOut  `json:"bastion"`
	Nodes   []serverOut `json:"nodes"`
}

func (a *App) clusterShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <cluster-fqdn>",
		Short: "Show a cluster with its bastion and nodes",
		Long: `Find the cluster by its name (FQDN) and show its status, bastion and nodes. The org the name
points to (the name minus its first label) is searched first; --org narrows the search to one org.`,
		Example: `  gluekube-ssh cluster show nonprod.foobar.onglueops.com --profile nonprod -o json`,
		Args:    cobra.ExactArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return usage("cluster name is empty")
			}
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			a.printer().Note("Resolving cluster %q...", name)
			r, err := autoglue.Resolve(cmd.Context(), cl, name, a.opts().Org)
			if err != nil {
				return err
			}
			out := clusterShowOut{
				Name: r.Cluster.Name, ID: r.Cluster.ID, Status: r.Cluster.Status,
				Org: r.Org.Name, OrgID: r.Org.ID, Nodes: []serverOut{},
			}
			if out.Name == "" {
				out.Name = name
			}
			if b := r.Cluster.Bastion; b != nil {
				s := serverOf(*b, "bastion")
				out.Bastion = &s
			}
			for _, n := range r.Cluster.Nodes() {
				out.Nodes = append(out.Nodes, serverOf(n, ""))
			}
			if a.opts().Output == "json" {
				return a.writeJSON(out)
			}
			fmt.Fprintf(a.Out, "cluster  %s\norg      %s\nstatus   %s\n\n", out.Name, out.Org, dash(out.Status))
			var rows [][]string
			if out.Bastion != nil {
				rows = append(rows, serverRow(*out.Bastion))
			}
			for _, n := range out.Nodes {
				rows = append(rows, serverRow(n))
			}
			a.table([]string{"ROLE", "HOSTNAME", "STATUS", "PUBLIC", "PRIVATE"}, rows)
			return nil
		}),
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func serverRow(s serverOut) []string {
	return []string{dash(strings.ToLower(s.Role)), dash(s.Hostname), dash(s.Status), dash(s.PublicIP), dash(s.PrivateIP)}
}
