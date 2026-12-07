package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/kube"
	"github.com/glueops/gluekube-ssh/internal/sshx"
)

// pick says which server of the cluster a command goes to: the named node, the bastion, or
// (neither) the first master.
type pick struct {
	node    string
	bastion bool
}

// session is a resolved cluster with its key agent: everything an ssh command needs. Close it.
type session struct {
	app     *App
	client  *autoglue.Client
	res     *autoglue.Resolved
	agent   *sshx.Agent
	bastion autoglue.Server
	node    autoglue.Server // zero when direct
	direct  bool            // the target is the bastion itself
	bAddr   string
	nAddr   string
}

// resolve is the client of the selected profile and the cluster it finds by name.
func (a *App) resolve(ctx context.Context, fqdn string) (*autoglue.Client, config.Profile, *autoglue.Resolved, error) {
	cl, p, err := a.client()
	if err != nil {
		return nil, p, nil, err
	}
	a.printer().Note("Resolving cluster %q...", fqdn)
	res, err := autoglue.Resolve(ctx, cl, fqdn, a.opts().Org)
	if err != nil {
		return nil, p, nil, err
	}
	return cl, p, res, nil
}

// openSession finds the cluster, chooses the server, starts a private key agent and puts the
// bastion's and the server's SSH keys in it (fetched from AutoGlue, never written to disk). The
// user's own ssh-agent is not touched.
func (a *App) openSession(ctx context.Context, fqdn string, p pick) (*session, error) {
	cl, _, res, err := a.resolve(ctx, fqdn)
	if err != nil {
		return nil, err
	}
	b := res.Cluster.Bastion
	if b == nil || b.PublicIP == "" {
		return nil, fmt.Errorf("cluster %q has no bastion - cannot connect", fqdn)
	}
	s := &session{app: a, client: cl, res: res, bastion: *b, bAddr: b.PublicIP, direct: p.bastion}
	if err := sshx.CheckAddr(s.bAddr); err != nil {
		return nil, fmt.Errorf("cluster %q bastion: %w", fqdn, err)
	}
	if !p.bastion {
		n, err := chooseNode(res.Cluster, p.node)
		if err != nil {
			return nil, err
		}
		s.node, s.nAddr = n, n.Address()
		if err := sshx.CheckAddr(s.nAddr); err != nil {
			return nil, fmt.Errorf("%s: %w", n.Hostname, err)
		}
	}
	if s.agent, err = sshx.StartAgent(a.AgentDir); err != nil {
		return nil, err
	}
	if err := s.loadKeys(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// chooseNode is the named node, or the first master.
func chooseNode(c autoglue.Cluster, hostname string) (autoglue.Server, error) {
	if hostname != "" {
		if n, ok := c.Node(hostname); ok {
			return n, nil
		}
		var names []string
		for _, n := range c.Nodes() {
			if n.Hostname != "" { // still being provisioned
				names = append(names, n.Hostname)
			}
		}
		return autoglue.Server{}, fmt.Errorf("cluster %q has no node %q (nodes: %s)", c.Name, hostname, strings.Join(names, ", "))
	}
	masters := c.Masters()
	if len(masters) == 0 {
		return autoglue.Server{}, fmt.Errorf("no master nodes found for cluster %q", c.Name)
	}
	return masters[0], nil
}

// loadKeys adds the bastion's key and the server's key to the agent, each once.
func (s *session) loadKeys(ctx context.Context) error {
	type want struct{ id, who string }
	wants := []want{{s.bastion.SSHKeyID, "the bastion"}}
	if !s.direct {
		wants = append(wants, want{s.node.SSHKeyID, s.node.Hostname})
	}
	seen := map[string]bool{}
	for _, w := range wants {
		if w.id == "" {
			s.app.printer().Warn("%s has no ssh key id: ssh will only try keys you already have", w.who)
			continue
		}
		if seen[w.id] {
			continue
		}
		seen[w.id] = true
		key, err := s.client.SSHKey(ctx, s.res.Org.ID, w.id)
		if err != nil {
			return fmt.Errorf("load the ssh key of %s: %w", w.who, err)
		}
		if err := s.agent.AddKey("gluekube:"+w.id, string(key.PrivateKey)); err != nil {
			return fmt.Errorf("ssh key %s of %s: %w", w.id, w.who, err)
		}
	}
	return nil
}

// Close stops the key agent: the keys are gone from memory and the socket from disk.
func (s *session) Close() { _ = s.agent.Close() }

// target is the hostname of the server the session goes to.
func (s *session) target() string {
	if s.direct {
		return s.bastion.Hostname
	}
	return s.node.Hostname
}

// role is "bastion" or the node's role.
func (s *session) role() string {
	if s.direct {
		return "bastion"
	}
	return strings.ToLower(s.node.Role)
}

// cmd is the ssh invocation for the session's target with these ssh options and remote command.
func (s *session) cmd(opts, remote []string) (sshx.Cmd, error) {
	t := sshx.Target{Agent: s.agent.Socket(), Bastion: s.bAddr}
	if !s.direct {
		t.Node = s.nAddr
	}
	args, err := sshx.Args(t, opts, remote)
	if err != nil {
		return sshx.Cmd{}, err
	}
	return sshx.Cmd{Args: args, Env: sshx.Env(os.Environ(), s.agent.Socket())}, nil
}

// limitBuffer keeps the first max bytes written and notes that it dropped the rest. It never
// fails a write, so the process writing to it is not held up.
type limitBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); len(p) > room {
		if room > 0 {
			b.buf.Write(p[:room])
		}
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitBuffer) String() string { return b.buf.String() }

// tail is the last few lines of s, for an error message.
func tail(s string) string {
	s = strings.TrimSpace(s)
	lines := strings.Split(s, "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	out := strings.Join(lines, "; ")
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	return out
}

// accessFlags are the flags of the commands that go to one node of a cluster.
type accessFlags struct {
	node       string
	kubeconfig string
	localPort  int
	detach     bool
}

func checkPort(port int) error {
	if port < 1 || port > 65535 {
		return usage("--local-port must be between 1 and 65535, got %d", port)
	}
	return nil
}

func clusterArg(args []string) (string, error) {
	name := strings.TrimSpace(args[0])
	if name == "" {
		return "", usage("cluster name is empty")
	}
	return name, nil
}

// kubeconfigTarget is the file to write: --kubeconfig, or ~/.kube/config. A file there that
// gluekube-ssh did not write is replaced only after a yes (--yes without a terminal), with a copy
// kept; it is asked now, before any network work, so a "no" costs nothing. needBackup says to keep
// that copy.
func (a *App) kubeconfigTarget(flag string) (path string, needBackup bool, err error) {
	path = flag
	if path == "" {
		if path, err = kube.DefaultPath(); err != nil {
			return "", false, err
		}
	}
	existing, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(existing)) == 0 || kube.Ours(existing) {
		return path, false, nil
	}
	if err := a.confirm(fmt.Sprintf("%s holds a kubeconfig that gluekube-ssh did not write. Replace it (a copy is kept next to it)?", path)); err != nil {
		return "", false, err
	}
	return path, true, nil
}

// fetchKubeconfig reads /etc/kubernetes/admin.conf off the session's node and points it at the
// forward on the local port. Nothing is written yet.
func (a *App) fetchKubeconfig(ctx context.Context, s *session, port int) (data []byte, server string, err error) {
	c, err := s.cmd(sshx.BatchOpts, []string{"sudo", "cat", "/etc/kubernetes/admin.conf"})
	if err != nil {
		return nil, "", err
	}
	// no PTY: it would translate newlines and let a banner into the captured file
	out, errb := &limitBuffer{max: 1 << 20}, &limitBuffer{max: 8 << 10}
	c.Stdout, c.Stderr = out, errb
	a.printer().Note("Fetching kubeconfig from %s...", s.target())
	code, err := a.Runner.Run(ctx, c)
	if err != nil {
		return nil, "", fmt.Errorf("run ssh: %w", err)
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err() // interrupted: exit 130, not "could not connect"
	}
	if code != 0 {
		return nil, "", fmt.Errorf("fetch the kubeconfig from %s: ssh exited %d: %s", s.target(), code, tail(errb.String()))
	}
	if out.truncated {
		return nil, "", fmt.Errorf("the kubeconfig from %s is larger than 1 MiB: not a kubeconfig", s.target())
	}
	data, server, err = kube.Rewrite([]byte(out.String()), port)
	if err != nil {
		return nil, "", fmt.Errorf("the answer of %s is not usable: %w", s.target(), err)
	}
	return data, server, nil
}

// saveKubeconfig writes data to path, after a copy of what is there when needBackup. It returns
// the copy's path ("" if none).
func (a *App) saveKubeconfig(path string, data []byte, needBackup bool) (backup string, err error) {
	if needBackup {
		if backup, err = kube.Backup(path, time.Now()); err != nil {
			return "", err
		}
	}
	return backup, kube.WriteAtomic(path, data)
}

func (a *App) forwardStore() (forward.Store, error) {
	dir := a.StateDir
	if dir == "" {
		var err error
		if dir, err = forward.DefaultDir(); err != nil {
			return forward.Store{}, err
		}
	}
	return forward.Store{Dir: dir}, nil
}

// ensureLocalPort makes sure the forward can listen on the port. A process that holds it is named
// and stopped only after a yes (--yes without a terminal), with SIGTERM and then SIGKILL, never
// sudo: the bash script killed it with kill -9 unasked. Another port (--local-port) avoids all of it.
func (a *App) ensureLocalPort(port int) error {
	err := forward.CheckPort(port)
	if err == nil {
		return nil
	}
	if !errors.Is(err, forward.ErrBusy) {
		return err
	}
	var holders []forward.Holder
	for _, h := range a.Procs.Holders(port) {
		if h.PID != os.Getpid() {
			holders = append(holders, h)
		}
	}
	if len(holders) == 0 {
		return fmt.Errorf("local port %d is in use by a process that cannot be identified (another user's?): stop it, or choose another port with --local-port", port)
	}
	names := make([]string, 0, len(holders))
	for _, h := range holders {
		names = append(names, fmt.Sprintf("pid %d (%s)", h.PID, h.Comm))
	}
	if err := a.confirm(fmt.Sprintf("Local port %d is held by %s. Stop it (or choose another port with --local-port)?", port, strings.Join(names, ", "))); err != nil {
		return err
	}
	for _, h := range holders {
		if err := a.Procs.Stop(h.PID); err != nil {
			return fmt.Errorf("free local port %d: %w (choose another port with --local-port)", port, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for forward.CheckPort(port) != nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("local port %d is still in use after stopping %s", port, strings.Join(names, ", "))
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// forwardOpts are the ssh options of a port forward: local port -> the master's API server. With
// ExitOnForwardFailure a bind clash fails at once instead of hanging.
func forwardOpts(port int) []string {
	return append(append([]string(nil), sshx.BatchOpts...), "-o", "ExitOnForwardFailure=yes", "-N", "-L", forward.Spec(port))
}

// runForward holds the forward in the foreground until ssh ends or the command is interrupted.
// Ctrl-C (or SIGTERM) is how it is meant to end, so that is success, as in the bash script. An
// ssh that fails within 4 seconds is "could not start"; one that dies later is a lost connection.
func (a *App) runForward(ctx context.Context, s *session, port int) error {
	c, err := s.cmd(forwardOpts(port), nil)
	if err != nil {
		return err
	}
	errb := &limitBuffer{max: 8 << 10}
	c.Stderr = teeWriter{a.Err, errb}
	a.printer().Info("Starting port forward: localhost:%d -> %s:%d (via %s)", port, s.target(), forward.RemotePort, s.bAddr)
	a.printer().Note("Leave this running; use kubectl from another terminal (e.g. kubectl get nodes).")
	a.printer().Note("Press Ctrl+C to stop.")
	start := time.Now()
	code, err := a.Runner.Run(ctx, c)
	if err != nil {
		return fmt.Errorf("run ssh: %w", err)
	}
	if code == 0 || code == 130 || code == 143 || ctx.Err() != nil {
		a.printer().Plain("Port forward closed.")
		return nil
	}
	if time.Since(start) < 4*time.Second {
		return fmt.Errorf("port forward failed to start (ssh exit %d after %ds): %s", code, int(time.Since(start).Seconds()), tail(errb.String()))
	}
	return fmt.Errorf("port forward ended: ssh exited %d: %s", code, tail(errb.String()))
}

type teeWriter struct {
	a, b interface{ Write([]byte) (int, error) }
}

func (t teeWriter) Write(p []byte) (int, error) {
	_, _ = t.b.Write(p)
	return t.a.Write(p)
}

// startForward starts the forward detached (its own session, output in a log) and returns when the
// local port accepts connections, which is after ssh has authenticated, so the key agent is no
// longer needed and the forward keeps running after this command exits. It is recorded for
// `port-forward list` and `stop`.
func (a *App) startForward(ctx context.Context, s *session, port int) (forward.Entry, error) {
	st, err := a.forwardStore()
	if err != nil {
		return forward.Entry{}, err
	}
	logf, err := st.OpenLog(port)
	if err != nil {
		return forward.Entry{}, err
	}
	defer logf.Close()
	c, err := s.cmd(forwardOpts(port), nil)
	if err != nil {
		return forward.Entry{}, err
	}
	c.Stdout, c.Stderr = logf, logf
	proc, err := a.Runner.Start(c)
	if err != nil {
		return forward.Entry{}, fmt.Errorf("start ssh: %w", err)
	}
	wait := a.ForwardWait
	if wait == 0 {
		wait = 30 * time.Second
	}
	fail := func(format string, args ...any) (forward.Entry, error) {
		_ = a.Procs.Stop(proc.PID)
		b, _ := os.ReadFile(st.LogPath(port))
		msg := fmt.Sprintf(format, args...)
		if t := tail(string(b)); t != "" {
			msg += ": " + t
		}
		return forward.Entry{}, errors.New(msg)
	}
	a.printer().Note("Starting port forward: localhost:%d -> %s:%d (via %s)...", port, s.target(), forward.RemotePort, s.bAddr)
	timeout := time.After(wait)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for up := false; !up; {
		select {
		case <-ctx.Done():
			_ = a.Procs.Stop(proc.PID)
			return forward.Entry{}, ctx.Err()
		case code := <-proc.Done:
			b, _ := os.ReadFile(st.LogPath(port))
			return forward.Entry{}, fmt.Errorf("the port forward ssh exited (%d) before it was up: %s", code, tail(string(b)))
		case <-timeout:
			return fail("the port forward did not come up within %s", wait)
		case <-tick.C:
			if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond); err == nil {
				conn.Close()
				up = true
			}
		}
	}
	e := forward.Entry{PID: proc.PID, LocalPort: port, Cluster: s.res.Cluster.Name, Node: s.node.Hostname, Started: time.Now().UTC(), Log: st.LogPath(port)}
	if err := st.Add(e); err != nil {
		_ = a.Procs.Stop(proc.PID)
		return forward.Entry{}, fmt.Errorf("record the forward: %w", err)
	}
	return e, nil
}
