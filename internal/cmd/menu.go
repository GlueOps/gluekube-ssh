package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/repo"
	"github.com/glueops/gluekube-ssh/internal/sshx"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

// The interactive menu: what the codespace ran as `gluekube_ssh`. Every item runs the subcommand
// of the same area through a fresh command tree, and every list is the -o json form of one, so
// the menu and the commands cannot drift apart. The flow and the wording are the bash menu's:
// profile manager, organisation, cluster, then what to do with it.

const (
	itemSelectProfile = "Select Profile"
	itemAddProfile    = "Add New Profile"
	itemDeleteProfile = "Delete Profile"
	itemQuit          = "Quit"

	itemQuick     = "🚀 Quick connect (fresh kubeconfig + port-forward)"
	itemSSH       = "🔗 SSH to servers"
	itemAnsible   = "🅰️ Ansible shell (run across nodes)"
	itemForward   = "📡 Port forward to master (6443)"
	itemKubeconf  = "⚙️ Setup ~/.kube/config"
	itemActions   = "⚡ Cluster Actions"
	itemStopFwd   = "🛑 Stop Port Forward"
	itemTrigger   = "🚀 Trigger"
	itemView      = "📊 View"
	itemRefresh   = "🔄 Refresh"
	itemShell     = "🐚 Open shell in repository"
	repoOnlyLabel = " (repo only)"

	endpointProd    = config.ProdEndpoint + " (Prod)"
	endpointNonprod = config.NonprodEndpoint + " (Nonprod/Dev)"
	endpointCustom  = "Custom (enter URL)"
)

type menu struct {
	a         *App
	profile   string // the selected profile
	fixed     bool   // --profile was given: no profile manager
	org       string // the selected organisation (name), passed to every command about a cluster
	localPort int
}

func (a *App) menuCmd() *cobra.Command {
	var localPort int
	c := &cobra.Command{
		Use:   "menu",
		Short: "The interactive menu (what gluekube_ssh runs)",
		Long: `The interactive menu: profile, organisation, cluster, then quick connect, SSH, the Ansible shell, a port
forward, the kubeconfig, cluster actions and the captain repository, as the codespace's gluekube_ssh offered
them. Each item runs the command of the same name, so everything here is also a command (with -o json).

--profile starts from a saved profile. Esc or Ctrl-C at a menu goes back; Ctrl-C while an item runs stops that
item and returns to the menu. A port forward started from the menu is stopped when you leave its menu.
This binary run as gluekube_ssh (the old name) with no arguments, or only --profile, opens this menu.

It needs a terminal; scripts and agents use the commands.`,
		Args: cobra.NoArgs,
		RunE: a.run(func(cmd *cobra.Command, _ []string) error {
			if a.opts().Output == "json" {
				return usage("the menu is interactive: use the commands for -o json")
			}
			if !a.Prompt.Interactive() {
				return usage("the menu needs a terminal: use the commands (`gluekube-ssh --help`) from a script")
			}
			if err := checkPort(localPort); err != nil {
				return err
			}
			m := &menu{a: a, localPort: localPort}
			if name := a.opts().Profile; name != "" {
				p, err := a.profile() // refuses a profile that is not there, before any menu
				if err != nil {
					return err
				}
				m.profile, m.fixed = p.Name, true
			}
			// Main's context is cancelled by Ctrl-C. The menu must not be: Ctrl-C during an item
			// stops only the item (itemContext), and every list the menu loads afterwards still
			// needs a live context. SIGTERM still ends the whole menu.
			ctx, stop := signal.NotifyContext(context.WithoutCancel(cmd.Context()), syscall.SIGTERM)
			defer stop()
			return m.run(ctx)
		}),
	}
	c.Flags().IntVar(&localPort, "local-port", forward.RemotePort, "local port of the forwards and kubeconfigs the menu makes")
	return c
}

// menuArgs is what the old name means: this binary run as gluekube_ssh, with no arguments or only
// --profile <name>, is the menu. Under its own name, no arguments is the help, so a script that
// forgets a command is not left at a prompt.
func menuArgs(argv0 string, args []string) []string {
	if filepath.Base(argv0) != "gluekube_ssh" {
		return args
	}
	if len(args) == 0 || (len(args) == 2 && args[0] == "--profile") || (len(args) == 1 && strings.HasPrefix(args[0], "--profile=")) {
		return append([]string{"menu"}, args...)
	}
	return args
}

// child is an App with the same dependencies and no command state, for running one command while
// the menu's own is still active.
func (a *App) child() *App {
	c := *a
	c.v, c.p, c.yes, c.running = nil, nil, false, false
	return &c
}

// itemContext is the context an item runs under: Ctrl-C cancels it and nothing else, so the menu
// survives.
func itemContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.WithoutCancel(ctx), os.Interrupt, syscall.SIGTERM)
}

// global are the settings every command of the menu gets: the profile, the org once there is one,
// and --yes if the menu was started with it.
func (m *menu) global(withOrg bool) []string {
	args := []string{"--profile", m.profile}
	if withOrg && m.org != "" {
		args = append(args, "--org", m.org)
	}
	if m.a.opts().Yes {
		args = append(args, "--yes")
	}
	if m.a.opts().NoColor {
		args = append(args, "--no-color")
	}
	return args
}

// item runs a command with the terminal; what it prints is the output. It returns the exit code.
func (m *menu) item(ctx context.Context, withOrg bool, args ...string) int {
	ictx, stop := itemContext(ctx)
	defer stop()
	c := m.a.child()
	c.inMenu = true
	return c.Execute(ictx, append(append([]string(nil), args...), m.global(withOrg)...))
}

// query runs the -o json form of a command and decodes what it printed. Nothing reaches the screen:
// on failure the error is what the command said.
func (m *menu) query(ctx context.Context, out any, withOrg bool, args ...string) error {
	// Ctrl-C stops the load (as it does an item) and not the menu
	ictx, stop := itemContext(ctx)
	defer stop()
	var stdout, stderr bytes.Buffer
	c := m.a.child()
	c.Out, c.Err, c.In = &stdout, &stderr, strings.NewReader("")
	rc := c.Execute(ictx, append(append(append([]string(nil), args...), "-o", "json"), m.global(withOrg)...))
	if rc != 0 {
		if ictx.Err() != nil {
			return errors.New("interrupted")
		}
		// the command answered {"error": ...} on stdout: that is the message, without the progress
		// lines ("Resolving cluster ...") that share stderr with it
		var failed struct {
			Error string `json:"error"`
		}
		msg := ""
		if json.Unmarshal(stdout.Bytes(), &failed) == nil {
			msg = strings.TrimSpace(failed.Error)
		}
		if msg == "" {
			msg = strings.TrimSpace(strings.ReplaceAll(tail(stderr.String()), "❌ ", ""))
		}
		if msg == "" {
			msg = fmt.Sprintf("%s failed (exit %d)", args[0], rc)
		}
		return errors.New(msg)
	}
	return json.Unmarshal(stdout.Bytes(), out)
}

func (m *menu) choose(title string, options ...string) (string, error) {
	return m.a.Prompt.Choose(title, options...)
}

func (m *menu) pause() { _ = m.a.Prompt.Pause("Press Enter to continue") }

// fail shows an error that is not a command's own and holds the screen so it is read.
func (m *menu) fail(format string, args ...any) {
	m.a.printer().Error(format, args...)
	m.pause()
}

// run is the profile manager, then the browse; it returns what Execute turns into the exit status.
func (m *menu) run(ctx context.Context) error {
	if m.fixed {
		return m.browse(ctx)
	}
	for {
		choice, err := m.choose("AutoGlue SSH - Profile Manager\nWhat would you like to do?", itemSelectProfile, itemAddProfile, itemDeleteProfile, itemQuit)
		if err != nil {
			return err
		}
		switch choice {
		case itemSelectProfile:
			if m.selectProfile() {
				if err := m.browse(ctx); err != nil {
					return err
				}
			}
		case itemAddProfile:
			m.addProfile(ctx)
		case itemDeleteProfile:
			m.deleteProfile(ctx)
		default: // Quit, Esc
			return nil
		}
	}
}

func (m *menu) profileNames() ([]string, error) {
	f, err := m.a.store().Load()
	if err != nil {
		return nil, err
	}
	return f.Names(), nil
}

func (m *menu) selectProfile() bool {
	names, err := m.profileNames()
	if err != nil {
		m.fail("%v", err)
		return false
	}
	if len(names) == 0 {
		m.a.printer().Warn("No profiles configured. Please add one first.")
		m.pause()
		return false
	}
	name, err := m.choose("Select a profile:", append(names, ui.Back)...)
	if err != nil || name == ui.Back || name == "" {
		return false
	}
	m.profile, m.org = name, ""
	return true
}

func (m *menu) addProfile(ctx context.Context) {
	name, err := m.a.Prompt.Input("Add New Profile\nProfile name (e.g., production)", "")
	if err != nil || name == "" {
		return
	}
	key, err := m.a.Prompt.Password("API Key")
	if err != nil || key == "" {
		return
	}
	choice, err := m.choose("Select API endpoint:", endpointProd, endpointNonprod, endpointCustom, ui.Back)
	if err != nil {
		return
	}
	var endpoint string
	switch choice {
	case endpointProd:
		endpoint = config.ProdEndpoint
	case endpointNonprod:
		endpoint = config.NonprodEndpoint
	case endpointCustom:
		if endpoint, err = m.a.Prompt.Input("API Endpoint URL (e.g., https://example.com/api/v1)", ""); err != nil || endpoint == "" {
			return
		}
	default:
		return
	}
	// the command checks the key with the API and saves nothing if it is refused; the key goes in
	// on stdin, as for a script
	args := []string{"profile", "add", name, "--endpoint", endpoint, "--api-key-stdin"}
	ictx, stop := itemContext(ctx)
	defer stop()
	c := m.a.child()
	c.In = strings.NewReader(key + "\n")
	if rc := c.Execute(ictx, args); rc != 0 {
		m.pause()
	}
}

func (m *menu) deleteProfile(ctx context.Context) {
	names, err := m.profileNames()
	if err != nil {
		m.fail("%v", err)
		return
	}
	if len(names) == 0 {
		m.a.printer().Warn("No profiles to delete.")
		m.pause()
		return
	}
	name, err := m.choose("Select profile to delete:", append(names, ui.Back)...)
	if err != nil || name == ui.Back || name == "" {
		return
	}
	// the command asks "Delete profile ...?" itself
	ictx, stop := itemContext(ctx)
	defer stop()
	if rc := m.a.child().Execute(ictx, []string{"profile", "remove", name}); rc != 0 && rc != ExitDeclined {
		m.pause()
	}
}

type orgsOut struct {
	Orgs []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"orgs"`
}

// browse is the organisation list. It returns when the operator goes back (and the error only for a
// failure the operator could not get past: no organisations, no way to list them).
func (m *menu) browse(ctx context.Context) error {
	for {
		var orgs orgsOut
		if err := m.query(ctx, &orgs, false, "org", "list"); err != nil {
			m.fail("%v", err)
			return err
		}
		if len(orgs.Orgs) == 0 {
			m.a.printer().Warn("No organizations found (check the profile's API key and endpoint)")
			m.pause()
			return errors.New("no organizations found")
		}
		names := make([]string, 0, len(orgs.Orgs))
		for _, o := range orgs.Orgs {
			names = append(names, o.Name)
		}
		choice, err := m.choose("Select organization:", append(names, ui.Back)...)
		if err != nil {
			return err
		}
		if choice == ui.Back || choice == "" {
			return nil
		}
		m.org = choice
		if err := m.clusters(ctx); err != nil {
			return err
		}
	}
}

type clusterEntry struct {
	name     string
	label    string
	autoglue bool
}

// clusterEntries are the org's clusters in AutoGlue and, when gh can list them, the captain repositories
// of that org that no cluster has (the bash menu listed one or the other).
func (m *menu) clusterEntries(ctx context.Context) []clusterEntry {
	var list struct {
		Clusters []struct {
			Name string `json:"name"`
		} `json:"clusters"`
	}
	if err := m.query(ctx, &list, true, "cluster", "list"); err != nil {
		m.a.printer().Warn("could not list the clusters: %v", err)
	}
	var out []clusterEntry
	seen := map[string]bool{}
	for _, c := range list.Clusters {
		if c.Name != "" && !seen[c.Name] {
			seen[c.Name] = true
			out = append(out, clusterEntry{name: c.Name, label: c.Name, autoglue: true})
		}
	}
	var only []string
	for _, r := range m.repos(ctx) {
		if !seen[r] {
			seen[r] = true
			only = append(only, r)
		}
	}
	sort.Strings(only)
	for _, r := range only {
		out = append(out, clusterEntry{name: r, label: r + repoOnlyLabel})
	}
	return out
}

// repos are the names of the captain repositories of the selected org: the GitHub repositories whose
// name ends in .<org>. gh missing, not logged in or offline is no repositories, not an error.
func (m *menu) repos(ctx context.Context) []string {
	if _, err := m.a.LookPath("gh"); err != nil {
		return nil
	}
	f, err := m.a.store().Load()
	if err != nil {
		return nil
	}
	p, ok := f.Find(m.profile)
	if !ok {
		return nil
	}
	var out, errb limitBuffer
	out.max, errb.max = 4<<20, 8<<10
	env := append(os.Environ(), "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0")
	code, err := m.a.Gh.Run(ctx, sshx.Cmd{Args: []string{"repo", "list", repo.GitHubOrg(p.APIEndpoint), "--limit", "200", "--json", "name", "-q", ".[].name"}, Env: env, Stdout: &out, Stderr: &errb})
	if err != nil || code != 0 {
		return nil
	}
	var names []string
	for _, line := range strings.Split(out.String(), "\n") {
		if line = strings.TrimSpace(line); strings.HasSuffix(line, "."+m.org) {
			names = append(names, line)
		}
	}
	return names
}

func (m *menu) clusters(ctx context.Context) error {
	for {
		entries := m.clusterEntries(ctx)
		if len(entries) == 0 {
			m.a.printer().Warn("No clusters found in organization '%s' (no AutoGlue clusters, no matching GitHub repos)", m.org)
			m.pause()
			return nil
		}
		labels := make([]string, 0, len(entries)+1)
		byLabel := map[string]clusterEntry{}
		for _, e := range entries {
			labels = append(labels, e.label)
			byLabel[e.label] = e
		}
		choice, err := m.choose("Select cluster:", append(labels, ui.Back)...)
		if err != nil {
			return err
		}
		if choice == ui.Back || choice == "" {
			return nil
		}
		e := byLabel[choice]
		if !e.autoglue {
			m.repoOnly(ctx, e.name)
			continue
		}
		m.cluster(ctx, e.name)
	}
}

// repoOnly is a captain repository with no cluster in AutoGlue: it can only be cloned.
func (m *menu) repoOnly(ctx context.Context, name string) {
	item := "📦 Clone Captain Repository (" + name + ")"
	choice, err := m.choose("What would you like to do?", item, ui.Back)
	if err != nil || choice != item {
		return
	}
	m.clone(ctx, name)
}

func (m *menu) clone(ctx context.Context, name string) {
	if rc := m.item(ctx, true, "clone", name); rc != 0 {
		m.pause()
		return
	}
	choice, err := m.choose("What would you like to do?", itemShell, ui.Back)
	if err != nil || choice != itemShell {
		return
	}
	dir, err := filepath.Abs(name)
	if err != nil {
		m.fail("%v", err)
		return
	}
	m.a.printer().Plain("Opening shell in %s (type 'exit' to return)", dir)
	if err := m.a.OpenShell(ctx, dir); err != nil {
		m.fail("shell: %v", err)
	}
}

// server is a bastion or a node as the menus list it.
type server = serverOut

type showOut = clusterShowOut

func na(s string) string {
	if s == "" {
		return "N/A"
	}
	return s
}

func (m *menu) serverLabel(s server) string {
	return fmt.Sprintf("[%s] %s - Public: %s, Private: %s", strings.ToUpper(s.Role), s.Hostname, na(s.PublicIP), na(s.PrivateIP))
}

func (m *menu) cluster(ctx context.Context, name string) {
	for {
		var show showOut
		if err := m.query(ctx, &show, true, "cluster", "show", name); err != nil {
			m.fail("%v", err)
			return
		}
		status := show.Status
		if status == "" {
			status = "unknown"
		}
		var servers []server
		if show.Bastion != nil && show.Bastion.Hostname != "" {
			servers = append(servers, *show.Bastion)
		}
		for _, n := range show.Nodes {
			if n.Hostname != "" && n.Role != "" { // still being provisioned otherwise
				servers = append(servers, n)
			}
		}
		var masters []server
		for _, s := range servers {
			if strings.EqualFold(s.Role, "master") {
				masters = append(masters, s)
			}
		}
		var items []string
		if show.Bastion != nil && show.Bastion.PublicIP != "" && len(servers) > 0 {
			items = append(items, itemQuick, itemSSH, itemAnsible, itemForward, itemKubeconf)
		}
		cloneItem := "📦 Clone Captain Repository (" + name + ")"
		items = append(items, itemActions, cloneItem, ui.Back)
		choice, err := m.choose(fmt.Sprintf("Cluster: %s (%s %s) - What would you like to do?", name, statusIcon(status), status), items...)
		if err != nil || choice == ui.Back || choice == "" {
			return
		}
		switch choice {
		case itemQuick:
			m.quick(ctx, name, masters)
		case itemSSH:
			m.ssh(ctx, name, servers)
		case itemAnsible:
			if rc := m.item(ctx, true, "ansible", name); rc != 0 {
				m.pause()
			}
		case itemForward:
			m.portForward(ctx, name, masters)
		case itemKubeconf:
			m.kubeconfig(ctx, name, masters)
		case itemActions:
			m.actions(ctx, name)
		case cloneItem:
			m.clone(ctx, name)
		}
	}
}

// master is the master to use: the only one, or the one the operator picks. ok is false when there is
// none or the operator backed out.
func (m *menu) master(masters []server, title string) (server, bool) {
	switch len(masters) {
	case 0:
		m.a.printer().Warn("No master nodes found")
		m.pause()
		return server{}, false
	case 1:
		return masters[0], true
	}
	labels := make([]string, 0, len(masters)+1)
	by := map[string]server{}
	for _, s := range masters {
		l := fmt.Sprintf("[%s] %s (%s)", strings.ToUpper(s.Role), s.Hostname, na(s.Status))
		labels = append(labels, l)
		by[l] = s
	}
	choice, err := m.choose(title, append(labels, ui.Back)...)
	if err != nil || choice == ui.Back || choice == "" {
		return server{}, false
	}
	return by[choice], true
}

func (m *menu) quick(ctx context.Context, name string, masters []server) {
	s, ok := m.master(masters, "Select master (fresh kubeconfig + port-forward):")
	if !ok {
		return
	}
	m.a.printer().Info("Quick connect: %s", s.Hostname)
	m.item(ctx, true, "kubectl", name, "--node", s.Hostname, "--local-port", fmt.Sprint(m.localPort))
	m.pause()
}

func (m *menu) kubeconfig(ctx context.Context, name string, masters []server) {
	s, ok := m.master(masters, "Select master node to get kubeconfig from:")
	if !ok {
		return
	}
	m.item(ctx, true, "kubeconfig", name, "--node", s.Hostname, "--local-port", fmt.Sprint(m.localPort))
	m.pause()
}

// ssh lists the servers until the operator goes back; after a session it returns to the list.
func (m *menu) ssh(ctx context.Context, name string, servers []server) {
	labels := make([]string, 0, len(servers)+1)
	by := map[string]server{}
	for _, s := range servers {
		l := m.serverLabel(s)
		for by[l].Hostname != "" {
			l += " "
		}
		labels = append(labels, l)
		by[l] = s
	}
	for {
		choice, err := m.choose("Select server to SSH into:", append(labels, ui.Back)...)
		if err != nil || choice == ui.Back || choice == "" {
			return
		}
		s := by[choice]
		args := []string{"ssh", name, "--node", s.Hostname}
		if strings.EqualFold(s.Role, "bastion") {
			args = []string{"ssh", name, "--bastion"}
		}
		if rc := m.item(ctx, true, args...); rc != 0 {
			m.pause()
		}
	}
}

// portForward is the bash port-forward menu: pick a master to forward, see it is active, stop it. The
// forward started here is stopped when the operator leaves.
func (m *menu) portForward(ctx context.Context, name string, masters []server) {
	if len(masters) == 0 {
		m.a.printer().Warn("No master nodes found")
		m.pause()
		return
	}
	defer m.stopForward(ctx, name, false)
	for {
		active := m.activeForward(ctx, name)
		var items []string
		by := map[string]server{}
		for _, s := range masters {
			l := fmt.Sprintf("[%s] %s (%s)", strings.ToUpper(s.Role), s.Hostname, na(s.Status))
			items = append(items, l)
			by[l] = s
		}
		title := "Select master node for kubectl port forward:"
		if active != nil {
			title = fmt.Sprintf("✓ Port forward active: localhost:%d -> %s:%d (PID: %d)\n%s", active.LocalPort, active.Node, forward.RemotePort, active.PID, title)
			items = append(items, itemStopFwd)
		}
		choice, err := m.choose(title, append(items, ui.Back)...)
		if err != nil || choice == ui.Back || choice == "" {
			return
		}
		if choice == itemStopFwd {
			m.stopForward(ctx, name, true)
			continue
		}
		if active != nil {
			m.stopForward(ctx, name, false)
		}
		s := by[choice]
		if rc := m.item(ctx, true, "port-forward", name, "--node", s.Hostname, "--local-port", fmt.Sprint(m.localPort), "--detach"); rc != 0 {
			m.pause()
		}
	}
}

func (m *menu) activeForward(ctx context.Context, cluster string) *forward.Entry {
	var list struct {
		Forwards []forward.Entry `json:"forwards"`
	}
	if err := m.query(ctx, &list, false, "port-forward", "list"); err != nil {
		return nil
	}
	for i := range list.Forwards {
		if list.Forwards[i].Cluster == cluster {
			return &list.Forwards[i]
		}
	}
	return nil
}

func (m *menu) stopForward(ctx context.Context, cluster string, say bool) {
	if m.activeForward(ctx, cluster) == nil {
		return
	}
	var stderr bytes.Buffer
	c := m.a.child()
	c.Out, c.Err = io.Discard, &stderr
	if rc := c.Execute(context.WithoutCancel(ctx), append([]string{"port-forward", "stop", cluster}, m.global(false)...)); rc != 0 {
		m.a.printer().Error("could not stop the port forward: %s", tail(stderr.String()))
		return
	}
	if say {
		m.a.printer().Success("Port forward stopped")
	}
}

func (m *menu) actions(ctx context.Context, name string) {
	for {
		choice, err := m.choose("Cluster Actions - What would you like to do?", itemTrigger, itemView, ui.Back)
		if err != nil || choice == ui.Back || choice == "" {
			return
		}
		if choice == itemTrigger {
			m.trigger(ctx, name)
		} else {
			m.view(ctx, name)
		}
	}
}

func (m *menu) trigger(ctx context.Context, name string) {
	for {
		var list struct {
			Actions []actionOut `json:"actions"`
		}
		if err := m.query(ctx, &list, true, "action", "list", name); err != nil {
			m.fail("Failed to fetch actions: %v", err)
			return
		}
		if len(list.Actions) == 0 {
			m.a.printer().Warn("No actions available")
			m.pause()
			return
		}
		labels := make([]string, 0, len(list.Actions)+1)
		by := map[string]actionOut{}
		for _, x := range list.Actions {
			desc := x.Description
			if desc == "" {
				desc = "No description"
			}
			l := fmt.Sprintf("[%s] %s", x.Label, desc)
			for by[l].ID != "" {
				l += " "
			}
			labels = append(labels, l)
			by[l] = x
		}
		choice, err := m.choose("Select action to run:", append(labels, ui.Back)...)
		if err != nil || choice == ui.Back || choice == "" {
			return
		}
		// the command asks "Run action ... on cluster ...?" itself, then queues the run
		if m.item(ctx, true, "action", "run", name, by[choice].ID) != ExitDeclined {
			m.pause() // a "no" to the question goes straight back, as in the bash menu
		}
	}
}

func (m *menu) view(ctx context.Context, name string) {
	for {
		var list struct {
			Runs []runOut `json:"runs"`
		}
		if err := m.query(ctx, &list, true, "run", "list", name); err != nil {
			m.fail("Failed to fetch cluster runs: %v", err)
			return
		}
		if len(list.Runs) == 0 {
			m.a.printer().Warn("No cluster runs found")
			m.pause()
			return
		}
		labels := make([]string, 0, len(list.Runs)+2)
		by := map[string]runOut{}
		for _, r := range list.Runs {
			l := fmt.Sprintf("[%s %s] %s - %s (%s)", statusIcon(r.Status), r.Status, r.Action, fmtTime(r.CreatedAt), relTime(r.CreatedAt, m.a.Now()))
			for by[l].ID != "" {
				l += " "
			}
			labels = append(labels, l)
			by[l] = r
		}
		choice, err := m.choose("Select run to view details:", append(labels, itemRefresh, ui.Back)...)
		if err != nil || choice == ui.Back || choice == "" {
			return
		}
		if choice == itemRefresh {
			continue
		}
		// Shown once: --wait here held the screen for up to 30 minutes with nothing but status changes,
		// and Ctrl-C was the only way out. Refresh (in the list) looks again.
		m.item(ctx, true, "run", "show", name, by[choice].ID)
		m.pause()
	}
}

// defaultShell opens the user's shell in dir and returns when it exits.
func (a *App) defaultShell(ctx context.Context, dir string) error {
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/sh"
	}
	c := exec.CommandContext(ctx, sh)
	c.Dir = dir
	if f, ok := a.In.(*os.File); ok {
		c.Stdin = f
	}
	c.Stdout, c.Stderr = a.Out, a.Err
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil // the shell's own exit status is not a failure
	}
	return err
}
