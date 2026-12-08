// Package cmd is the gluekube-ssh command line: the cobra tree, flag/env binding through
// viper, and the exit codes.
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
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/sshx"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

// Exit codes. 0 is done and 1 a failure.
const (
	ExitUsage    = 2 // a command line that cannot run
	ExitDeclined = 3 // a confirmation was answered no: nothing was changed
)

// ExitError carries a specific exit code. Its message, if any, has already been printed
// when Silent is set.
type ExitError struct {
	Code   int
	Err    error
	Silent bool
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// ProcOps is what the commands do to other processes. Tests replace it.
type ProcOps struct {
	Holders   func(port int) []forward.Holder // the processes listening on a local port
	IsForward func(pid, port int) bool        // pid is an ssh forwarding that port to the API
	Stop      func(pid int) error             // SIGTERM, then SIGKILL; never sudo
}

// App holds what every command shares. Tests replace the fields after NewApp.
type App struct {
	Version, Commit string
	Out, Err        io.Writer
	In              io.Reader // stdin: --api-key-stdin, and the terminal of an ssh session
	Prompt          ui.Prompter
	ConfigPath      string      // the profiles file; "" is ~/.config/autoglue-ssh/config.json
	Runner          sshx.Runner // runs ssh
	Docker          sshx.Runner // runs docker, for the Ansible shell
	LookPath        func(string) (string, error)
	WorkDir         string        // the directory the Ansible shell mounts at /work; "" is the current one
	AgentDir        string        // where the private key agent's directory goes; "" is $XDG_RUNTIME_DIR or /tmp
	StateDir        string        // detached forwards and their logs; "" is ~/.local/state/gluekube-ssh
	ForwardWait     time.Duration // how long a detached forward may take to come up; 0 is 30s
	Procs           ProcOps
	Gh, Git         sshx.Runner // run gh and git, for clone
	Now             func() time.Time
	PollInterval    time.Duration                               // between looks at a run being waited for; 0 is 3s
	OpenShell       func(ctx context.Context, dir string) error // the menu's "open shell in repository"

	v *viper.Viper
	p *ui.Printer
	// yes is --yes, read from the flag alone: an exported environment variable outlives the
	// command it was set for, so only the explicit flag approves a confirmation.
	yes bool
	// running is set once a command's RunE has started: an error before that is a usage error.
	running bool
	// inMenu is set on the copy of the App the menu runs an item with: a "next, run this command"
	// hint is for people at a shell, and is noise on the menu's own screen.
	inMenu bool
}

// Options are the resolved global settings (flag > env > default).
type Options struct {
	Profile string
	Org     string
	Output  string
	Yes     bool
	NoColor bool
}

func (a *App) opts() Options {
	return Options{
		Profile: a.v.GetString("profile"),
		Org:     a.v.GetString("org"),
		Output:  a.v.GetString("output"),
		Yes:     a.yes,
		NoColor: a.v.GetBool("no-color"),
	}
}

// confirm is the one confirm path every mutating command uses (it honours --yes and fails
// fast without a terminal).
func (a *App) confirm(title string) error {
	return ui.Confirm(a.Prompt, a.printer(), a.yes, title)
}

// NewApp wires the real dependencies.
func NewApp(version, commit string, out, errw io.Writer) *App {
	a := &App{
		Version: version, Commit: commit, Out: out, Err: errw, In: os.Stdin, Prompt: ui.NewTTY(),
		Runner:   sshx.ExecRunner{},
		Docker:   sshx.ExecRunner{Binary: "docker"},
		LookPath: exec.LookPath,
		Gh:       sshx.ExecRunner{Binary: "gh"},
		Git:      sshx.ExecRunner{Binary: "git"},
		Now:      time.Now,
		Procs: ProcOps{
			Holders:   forward.Holders,
			IsForward: forward.IsForward,
			Stop:      func(pid int) error { return forward.Stop(pid, 3*time.Second) },
		},
	}
	a.OpenShell = a.defaultShell
	return a
}

// Root builds the command tree.
func (a *App) Root() *cobra.Command {
	a.v = viper.New()
	root := &cobra.Command{
		Use:   "gluekube-ssh",
		Short: "Reach GlueKube clusters through AutoGlue",
		Long: `gluekube-ssh reaches GlueKube clusters through AutoGlue: ssh through the bastion,
kubeconfig, port forward and the Ansible shell.

It is the Go replacement of the codespace's gluekube_ssh. Every command takes -o json
for one JSON object on stdout; only the --yes flag approves a change without a terminal.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       a.Version,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			a.p = ui.New(a.Out, a.Err, a.opts().NoColor)
			return nil
		},
	}
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	root.SetVersionTemplate(fmt.Sprintf("gluekube-ssh %s (%s)\n", a.Version, a.Commit))

	pf := root.PersistentFlags()
	pf.String("profile", "", "AutoGlue profile name; env: GLUEKUBE_SSH_PROFILE")
	pf.String("org", "", "AutoGlue organisation name; env: GLUEKUBE_SSH_ORG")
	pf.StringP("output", "o", "text", "output format: text or json")
	pf.BoolVarP(&a.yes, "yes", "y", false, "answer yes to confirmations (needed to change anything without a terminal); no environment variable sets it")
	pf.Bool("no-color", false, "no colour (also off when output is not a terminal, or NO_COLOR is set)")
	for _, name := range []string{"profile", "org", "output", "no-color"} {
		_ = a.v.BindPFlag(name, pf.Lookup(name))
	}
	a.v.SetEnvPrefix("GLUEKUBE_SSH")
	a.v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	a.v.AutomaticEnv()

	root.AddCommand(a.versionCmd(), a.profileCmd(), a.orgCmd(), a.clusterCmd(),
		a.sshCmd(), a.kubeconfigCmd(), a.kubectlCmd(), a.portForwardCmd(), a.ansibleCmd(),
		a.actionCmd(), a.runsCmd(), a.cloneCmd(), a.menuCmd())
	a.rejectUnknownSubcommands(root)
	// every error cobra raises before a command runs (unknown flag or command, a bad flag
	// value, wrong arguments) is a usage error: Execute maps it to exit 2 (a.running is false)
	a.markRunning(root)
	return root
}

func (a *App) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		RunE: a.run(func(*cobra.Command, []string) error {
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]string{"version": a.Version, "commit": a.Commit})
			}
			fmt.Fprintf(a.Out, "gluekube-ssh %s (%s)\n", a.Version, a.Commit)
			return nil
		}),
	}
}

// run wraps a command body. -o is checked first (anything but text or json is a usage error
// with nothing on stdout); then, with -o json, any error the body returns is also printed as
// {"error": ...} on stdout, so a script that asked for JSON always gets one object. The error
// itself still reaches Execute, which prints it on stderr and picks the exit code.
func (a *App) run(body func(cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if err := checkFormat(a.opts().Output); err != nil {
			return err
		}
		err := body(cmd, args)
		// a Silent ExitError has printed its own object (it carries the error): not a second one
		var ee *ExitError
		if err != nil && a.opts().Output == "json" && !(errors.As(err, &ee) && ee.Silent) {
			a.writeJSONError(err)
		}
		return err
	}
}

// usage is a command-line error: exit 2.
func usage(format string, args ...any) error {
	return ui.Usage(fmt.Errorf(format, args...))
}

func (a *App) store() config.Store {
	path := a.ConfigPath
	if path == "" {
		p, err := config.DefaultPath()
		if err != nil {
			return config.Store{}
		}
		path = p
	}
	return config.Store{Path: path}
}

// profile is the profile --profile (or GLUEKUBE_SSH_PROFILE) names. With no name and exactly one
// profile in the file, that one; otherwise the name is required, so a command never picks
// prod over nonprod on its own.
func (a *App) profile() (config.Profile, error) {
	st := a.store()
	if st.Path == "" {
		return config.Profile{}, errors.New("cannot find the home directory: no profiles file")
	}
	f, err := st.Load()
	if err != nil {
		return config.Profile{}, err
	}
	name := a.opts().Profile
	switch {
	case name == "" && len(f.Profiles) == 1:
		return f.Profiles[0], nil
	case name == "" && len(f.Profiles) == 0:
		return config.Profile{}, usage("no profiles in %s: add one with `gluekube-ssh profile add`", st.Path)
	case name == "":
		return config.Profile{}, usage("--profile is required (one of: %s)", strings.Join(f.Names(), ", "))
	}
	p, ok := f.Find(name)
	if !ok {
		return config.Profile{}, usage("profile %q not found in %s (have: %s)", name, st.Path, strings.Join(f.Names(), ", "))
	}
	return p, nil
}

// scopeFlags is " --profile <name>" (and " --org <name>" when one was given) for a command line this
// tool suggests to the user: with several profiles, as cde-init.sh seeds, a hint without it fails
// with "--profile is required".
func (a *App) scopeFlags() string {
	name := a.opts().Profile
	var s string
	if name != "" {
		s = " --profile " + name
	}
	if org := a.opts().Org; org != "" {
		s += " --org " + org
	}
	return s
}

// client is the AutoGlue client for the selected profile.
func (a *App) client() (*autoglue.Client, config.Profile, error) {
	p, err := a.profile()
	if err != nil {
		return nil, p, err
	}
	c, err := autoglue.New(p.APIEndpoint, p.APIKey, "gluekube-ssh/"+a.Version)
	if err != nil {
		return nil, p, fmt.Errorf("profile %q: %w", p.Name, err)
	}
	return c, p, nil
}

// table prints aligned columns to stdout (the text form of a list).
func (a *App) table(headers []string, rows [][]string) {
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(headers, "\t"))
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

// Execute runs the CLI and returns the process exit code.
func (a *App) Execute(ctx context.Context, args []string) int {
	args, err := legacyArgs(args)
	if err != nil {
		a.printer().Error("%v", err)
		a.usageJSON(args, err)
		return ExitUsage
	}
	root := a.Root()
	root.SetArgs(args)
	err = root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	if (ctx.Err() != nil && errors.Is(err, context.Canceled)) || errors.Is(err, ui.ErrInterrupted) {
		a.printer().Warn("interrupted")
		return 130
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		if !ee.Silent && ee.Err != nil {
			a.printer().Error("%v", ee.Err)
		}
		a.usageJSON(args, ee.Err)
		return ee.Code
	}
	if errors.Is(err, ui.ErrDeclined) {
		return ExitDeclined
	}
	a.printer().Error("%v", err)
	if errors.Is(err, ui.ErrUsage) || !a.running {
		a.usageJSON(args, err)
		return ExitUsage
	}
	return 1
}

// usageJSON answers on stdout when the command line asked for -o json but was rejected
// before any command ran (an unknown flag, a bad value for another flag): a script reads
// one stream.
func (a *App) usageJSON(args []string, err error) {
	if a.running || err == nil || !wantsJSON(args) {
		return
	}
	a.writeJSONError(err)
}

// writeJSON prints v as the one JSON object a -o json command writes on stdout.
func (a *App) writeJSON(v any) error {
	// not HTML-escaped: a command's output or an error with < > & stays readable
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := a.Out.Write(buf.Bytes())
	return err
}

// writeJSONError is the object a -o json command prints on stdout when it fails without a
// result of its own.
func (a *App) writeJSONError(err error) {
	_ = a.writeJSON(map[string]string{"error": err.Error()})
}

// checkFormat is the -o text|json check every command with that flag makes.
func checkFormat(output string) error {
	if output != "text" && output != "json" {
		return &ExitError{Code: ExitUsage, Err: fmt.Errorf("--output must be text or json, got %q", output)}
	}
	return nil
}

func wantsJSON(args []string) bool {
	for i, s := range args {
		switch {
		case s == "--":
			return false
		case s == "-o" || s == "--output":
			if i+1 < len(args) && args[i+1] == "json" {
				return true
			}
		case s == "-ojson" || s == "-o=json" || s == "--output=json":
			return true
		case strings.HasPrefix(s, "-") && !strings.HasPrefix(s, "--") && len(s) > 2:
			// combined shorthand: -yo json, -yojson
			if strings.HasSuffix(s, "ojson") || (strings.HasSuffix(s, "o") && i+1 < len(args) && args[i+1] == "json") {
				return true
			}
		}
	}
	return false
}

// markRunning wraps every command's RunE to record that the command line was accepted.
func (a *App) markRunning(c *cobra.Command) {
	if run := c.RunE; run != nil {
		c.RunE = func(cmd *cobra.Command, args []string) error {
			a.running = true
			return run(cmd, args)
		}
	}
	for _, sub := range c.Commands() {
		a.markRunning(sub)
	}
}

// printer is usable even when PersistentPreRunE did not run (flag errors).
func (a *App) printer() *ui.Printer {
	if a.p == nil {
		a.p = ui.New(a.Out, a.Err, a.v != nil && a.v.GetBool("no-color"))
	}
	return a.p
}

// Main is main.main. Ctrl-C or SIGTERM cancels the running command's context.
func Main(version, commit string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return NewApp(version, commit, os.Stdout, os.Stderr).Execute(ctx, menuArgs(os.Args[0], os.Args[1:]))
}

// rejectUnknownSubcommands makes a group command (one that only has subcommands) fail on an
// argument that is not one of them. Cobra returns a group's help and exit 0 before it ever
// validates arguments, so a script calling a subcommand that does not exist would silently
// do nothing. A group on its own still prints its help.
func (a *App) rejectUnknownSubcommands(c *cobra.Command) {
	for _, sub := range c.Commands() {
		if sub.HasSubCommands() && sub.Run == nil && sub.RunE == nil {
			// a.run: under -o json the refusal is still {"error": ...} on stdout, like every other failure
			sub.RunE = a.run(func(cmd *cobra.Command, args []string) error {
				if len(args) > 0 {
					return &ExitError{Code: ExitUsage, Err: fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())}
				}
				return cmd.Help()
			})
		}
		a.rejectUnknownSubcommands(sub)
	}
}

// interrupted is the end of a command that was cancelled (Ctrl-C, SIGTERM) while a child ran: nil if
// it was not. With -o json and an object to show (what was gathered so far), the object is printed
// with error "interrupted"; either way the exit status is 130.
func (a *App) interrupted(ctx context.Context, obj map[string]any) error {
	if ctx.Err() == nil {
		return nil
	}
	return a.interruptedWith(ctx.Err(), obj, "interrupted")
}

func (a *App) interruptedWith(err error, obj map[string]any, msg string) error {
	if obj == nil || a.opts().Output != "json" {
		return err
	}
	obj["error"] = msg
	if werr := a.writeJSON(obj); werr != nil {
		return werr
	}
	return &ExitError{Code: 130, Err: err, Silent: true}
}
