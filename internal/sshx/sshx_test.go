package sshx

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func TestCheckAddr(t *testing.T) {
	for _, ok := range []string{"10.0.0.2", "203.0.113.9", "node-1.internal", "fe80::1", "a_b"} {
		if err := CheckAddr(ok); err != nil {
			t.Errorf("CheckAddr(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "N/A", "1.2.3.4;reboot", "$(id)", "a b", "1.2.3.4`id`", "a|b", "x\ny", "a&b"} {
		if err := CheckAddr(bad); err == nil {
			t.Errorf("CheckAddr(%q) accepted", bad)
		}
	}
}

func idx(args []string, want string) int {
	for i, a := range args {
		if a == want {
			return i
		}
	}
	return -1
}

func proxyOf(t *testing.T, args []string) string {
	t.Helper()
	for _, a := range args {
		if strings.HasPrefix(a, "ProxyCommand=") {
			return a
		}
	}
	t.Fatalf("no ProxyCommand in %v", args)
	return ""
}

// N1: no agent forwarding, no nested ssh on the bastion; N2: the node is reached through a
// single ProxyCommand argument that states the host-key options itself.
func TestNodeArgsReachTheNodeThroughAProxyCommand(t *testing.T) {
	args, err := Args(Target{Bastion: "10.0.0.1", Node: "10.0.0.2"}, nil, []string{"sudo", "cat", "/etc/kubernetes/admin.conf"})
	if err != nil {
		t.Fatal(err)
	}
	if idx(args, "-A") >= 0 || idx(args, "-o ForwardAgent=yes") >= 0 {
		t.Fatalf("agent forwarding: %v", args)
	}
	if got := proxyOf(t, args); got != "ProxyCommand=ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o IdentitiesOnly=no -o ControlMaster=no -o ControlPath=none -o ForwardAgent=no -W %h:%p cluster@10.0.0.1" {
		t.Fatalf("proxy: %s", got)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "ssh ") {
			t.Fatalf("a nested ssh command is an argument: %q", a)
		}
	}
	for _, o := range []string{"ProxyJump=10.0.0.1", "ProxyJump"} {
		if idx(args, o) >= 0 {
			t.Fatalf("ProxyJump does not inherit the host-key options: %v", args)
		}
	}
	// N4: options before the destination, the remote command after it
	dest := idx(args, "cluster@10.0.0.2")
	if dest < 0 || idx(args, "sudo") != dest+1 || idx(args, "/etc/kubernetes/admin.conf") != dest+3 || len(args) != dest+4 {
		t.Fatalf("destination/command order: %v", args)
	}
	if last := idx(args, "-o"); last < 0 || last > dest {
		t.Fatalf("options after the destination: %v", args)
	}
}

// N5: keepalives on both hops.
func TestKeepalivesAreOnBothHops(t *testing.T) {
	args, _ := Args(Target{Bastion: "10.0.0.1", Node: "10.0.0.2"}, nil, nil)
	if n := strings.Count(strings.Join(args, " "), "ServerAliveInterval=15"); n != 2 {
		t.Fatalf("ServerAliveInterval appears %d times, want 2 (outer + proxy): %v", n, args)
	}
	if n := strings.Count(strings.Join(args, " "), "ServerAliveCountMax=3"); n != 2 {
		t.Fatalf("ServerAliveCountMax appears %d times, want 2", n)
	}
}

// The user's options go before the destination, after the fixed ones; a login shell has no command.
func TestOptionsAndNoRemoteCommand(t *testing.T) {
	args, err := Args(Target{Bastion: "10.0.0.1", Node: "10.0.0.2"}, []string{"-t"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if idx(args, "-t") < 0 || idx(args, "-t") > idx(args, "cluster@10.0.0.2") || args[len(args)-1] != "cluster@10.0.0.2" {
		t.Fatalf("%v", args)
	}
}

// The bastion itself is one direct hop: no ProxyCommand.
func TestBastionIsADirectHop(t *testing.T) {
	args, err := Args(Target{Bastion: "203.0.113.9"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if args[len(args)-1] != "cluster@203.0.113.9" || strings.Contains(strings.Join(args, " "), "ProxyCommand") {
		t.Fatalf("%v", args)
	}
}

// N3: both API-supplied addresses are guarded, because they reach a shell via the ProxyCommand.
func TestArgsRefuseHostileAddresses(t *testing.T) {
	for _, tc := range []Target{
		{Bastion: "1.2.3.4;touch /tmp/x", Node: "10.0.0.2"},
		{Bastion: "10.0.0.1", Node: "10.0.0.2 -oProxyCommand=x"},
		{Bastion: "10.0.0.1", Node: "N/A"},
		{Bastion: "", Node: "10.0.0.2"},
		{Bastion: "N/A"},
	} {
		if args, err := Args(tc, nil, nil); err == nil {
			t.Errorf("%+v accepted: %v", tc, args)
		}
	}
	if _, err := Args(Target{Bastion: "10.0.0.1", Node: "10.0.0.2", Agent: "/tmp/a b/x;rm"}, nil, nil); err == nil {
		t.Error("a hostile agent path was accepted")
	}
}

// The agent socket is named on both hops, so a user's ssh_config IdentityAgent cannot win.
func TestAgentSocketIsUsedOnBothHops(t *testing.T) {
	args, err := Args(Target{Agent: "/run/user/1000/gluekube-agent-1/a.sock", Bastion: "10.0.0.1", Node: "10.0.0.2"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(args, " "), "IdentityAgent=/run/user/1000/gluekube-agent-1/a.sock"); n != 2 {
		t.Fatalf("IdentityAgent appears %d times, want 2: %v", n, args)
	}
}

func TestEnvReplacesTheUsersAgentSocket(t *testing.T) {
	in := []string{"HOME=/h", "SSH_AUTH_SOCK=/users/own/agent", "PATH=/bin"}
	got := Env(in, "/tmp/mine/a.sock")
	if strings.Join(got, "|") != "HOME=/h|PATH=/bin|SSH_AUTH_SOCK=/tmp/mine/a.sock" {
		t.Fatalf("%v", got)
	}
	if got := Env(in, ""); strings.Join(got, "|") != strings.Join(in, "|") {
		t.Fatalf("%v", got)
	}
	if in[1] != "SSH_AUTH_SOCK=/users/own/agent" {
		t.Fatal("the input was modified")
	}
}

func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "sshx-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func testKeyPEM(t *testing.T) (string, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(blk)), sp
}

func TestAgentHoldsOnlyTheKeysAddedAndCleansUp(t *testing.T) {
	a, err := StartAgent(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	sock := a.Socket()
	if st, err := os.Stat(filepath.Dir(sock)); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("agent dir: %v %v", st, err)
	}
	k1, pub1 := testKeyPEM(t)
	k2, _ := testKeyPEM(t)
	if err := a.AddKey("bastion-key", k1); err != nil {
		t.Fatal(err)
	}
	if err := a.AddKey("node-key", k2); err != nil {
		t.Fatal(err)
	}

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := agent.NewClient(conn).List()
	conn.Close()
	if err != nil || len(keys) != 2 || keys[0].Comment != "bastion-key" || keys[1].Comment != "node-key" ||
		string(keys[0].Blob) != string(pub1.Marshal()) {
		t.Fatalf("%v %v", keys, err)
	}

	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(sock)); !os.IsNotExist(err) {
		t.Fatalf("agent dir left behind: %v", err)
	}
	if _, err := net.Dial("unix", sock); err == nil {
		t.Fatal("the agent still answers after Close")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// A key that cannot be added is an error that never contains the key.
func TestAddKeyErrorsDoNotLeakTheKey(t *testing.T) {
	a, err := StartAgent(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	bad := "-----BEGIN OPENSSH PRIVATE KEY-----\nc2VjcmV0LW1hdGVyaWFs\n-----END OPENSSH PRIVATE KEY-----\n"
	err = a.AddKey("k", bad)
	if err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Fatalf("err %v", err)
	}
	if err := a.AddKey("k", ""); err == nil {
		t.Fatal("an empty key was accepted")
	}
	// passphrase protected
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, _ := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("pw"))
	if err := a.AddKey("k", string(pem.EncodeToMemory(blk))); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("err %v", err)
	}
}

func TestStartAgentRefusesATooLongSocketPath(t *testing.T) {
	long := filepath.Join(shortDir(t), strings.Repeat("d", 90))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	if a, err := StartAgent(long); err == nil {
		a.Close()
		t.Fatal("accepted")
	}
	if ents, _ := os.ReadDir(long); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
}

func TestExecRunnerRunAndStart(t *testing.T) {
	r := ExecRunner{Binary: "sh"}
	var out strings.Builder
	code, err := r.Run(context.Background(), Cmd{Args: []string{"-c", "echo hi; exit 3"}, Stdout: &out})
	if err != nil || code != 3 || out.String() != "hi\n" {
		t.Fatalf("%d %v %q", code, err, out.String())
	}
	if code, err := r.Run(context.Background(), Cmd{Args: []string{"-c", "kill -9 $$"}}); err != nil || code != 128+9 {
		t.Fatalf("signalled: %d %v", code, err)
	}
	if _, err := (ExecRunner{Binary: "no-such-ssh-binary"}).Run(context.Background(), Cmd{}); err == nil {
		t.Fatal("a missing binary was not an error")
	}

	// the environment is the Cmd's, so SSH_AUTH_SOCK reaches ssh
	out.Reset()
	if _, err := r.Run(context.Background(), Cmd{Args: []string{"-c", "echo $SSH_AUTH_SOCK"}, Env: []string{"SSH_AUTH_SOCK=/x/y"}, Stdout: &out}); err != nil || out.String() != "/x/y\n" {
		t.Fatalf("%q %v", out.String(), err)
	}

	// cancelling the context ends the process with SIGTERM (143)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	if code, err := r.Run(ctx, Cmd{Args: []string{"-c", "sleep 30"}}); err != nil || code != 128+int(syscall.SIGTERM) || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel: %d %v after %v", code, err, time.Since(start))
	}

	p, err := r.Start(Cmd{Args: []string{"-c", "exit 4"}})
	if err != nil || p.PID <= 0 {
		t.Fatalf("%+v %v", p, err)
	}
	select {
	case code := <-p.Done:
		if code != 4 {
			t.Fatalf("Start exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Done never fired")
	}
}

// The argv is not only what we mean to say: real OpenSSH has to resolve it that way. `ssh -G`
// prints the configuration for an invocation without connecting.
func TestOpenSSHResolvesTheArgv(t *testing.T) {
	bin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh")
	}
	resolve := func(args []string) map[string][]string {
		t.Helper()
		out, err := exec.Command(bin, append([]string{"-G"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G %v: %v\n%s", args, err, out)
		}
		m := map[string][]string{}
		for _, line := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(line, " ")
			m[k] = append(m[k], v)
		}
		return m
	}
	sock := "/run/user/1000/gluekube-agent-123/a.sock"
	args, err := Args(Target{Agent: sock, Bastion: "10.0.0.1", Node: "10.0.0.2"}, append(append([]string(nil), BatchOpts...), "-o", "ExitOnForwardFailure=yes", "-N", "-L", "6443:localhost:6443"), nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := resolve(args)
	one := func(k string) string {
		if len(cfg[k]) != 1 {
			t.Fatalf("%s: %v", k, cfg[k])
		}
		return cfg[k][0]
	}
	for k, want := range map[string]string{
		"user": "cluster", "hostname": "10.0.0.2", "identityagent": sock, "stricthostkeychecking": "false",
		"userknownhostsfile": "/dev/null", "loglevel": "ERROR", "serveraliveinterval": "15", "serveralivecountmax": "3",
		"batchmode": "yes", "exitonforwardfailure": "yes", "forwardagent": "no", "localforward": "6443 [localhost]:6443",
	} {
		if got := one(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	proxy := one("proxycommand")
	if !strings.HasPrefix(proxy, "ssh ") || !strings.HasSuffix(proxy, " -W %h:%p cluster@10.0.0.1") {
		t.Fatalf("proxycommand %q", proxy)
	}

	// and the ProxyCommand's own ssh (what the shell will run) resolves to the bastion, same agent and options
	pargs := strings.Fields(strings.NewReplacer("%h", "10.0.0.2", "%p", "22").Replace(strings.TrimPrefix(proxy, "ssh ")))
	pcfg := resolve(pargs)
	if pcfg["user"][0] != "cluster" || pcfg["hostname"][0] != "10.0.0.1" || pcfg["identityagent"][0] != sock ||
		pcfg["stricthostkeychecking"][0] != "false" || pcfg["serveraliveinterval"][0] != "15" {
		t.Fatalf("proxy hop: %v", pcfg)
	}

	// the bastion itself, and a remote command after the destination
	cfg = resolve(mustArgs(t, Target{Bastion: "203.0.113.9"}, []string{"-t"}, []string{"uname", "-a"}))
	if cfg["hostname"][0] != "203.0.113.9" || cfg["user"][0] != "cluster" || cfg["requesttty"][0] != "true" || len(cfg["proxycommand"]) != 0 {
		t.Fatalf("bastion: %v", cfg)
	}
}

func mustArgs(t *testing.T, tg Target, opts, remote []string) []string {
	t.Helper()
	a, err := Args(tg, opts, remote)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A user's ~/.ssh/config must not be able to break a connection: IdentitiesOnly yes hides the private
// agent's keys, ControlMaster leaves a forward alive behind us, ForwardAgent yes hands the bastion
// and node keys to the node. Each override is on the node hop and on the bastion hop inside it.
func TestUserSSHConfigCannotOverrideTheEssentials(t *testing.T) {
	args, err := Args(Target{Agent: "/run/user/1000/gluekube-agent-1/a.sock", Bastion: "10.0.0.1", Node: "10.0.0.2"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, o := range []string{"IdentitiesOnly=no", "ControlMaster=no", "ControlPath=none", "ForwardAgent=no"} {
		if n := strings.Count(joined, o); n != 2 {
			t.Errorf("%s appears %d times, want 2 (outer + proxy): %v", o, n, args)
		}
	}
}
