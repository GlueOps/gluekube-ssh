package cmd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/sshx"
)

// adminConf is what `sudo cat /etc/kubernetes/admin.conf` prints on a master.
const adminConf = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Q0FEQVRB
    server: https://10.0.0.3:6443
  name: kubernetes
contexts:
- context:
    cluster: kubernetes
    user: kubernetes-admin
  name: kubernetes-admin@kubernetes
current-context: kubernetes-admin@kubernetes
kind: Config
preferences: {}
users:
- name: kubernetes-admin
  user:
    client-certificate-data: Q0VSVA==
    client-key-data: S0VZREFUQQ==
`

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

// sshRun is one recorded ssh invocation. Keys is what the private agent held while it ran.
type sshRun struct {
	Args  []string
	Env   []string
	Keys  []string
	Stdin any
	Sock  string
}

func (r sshRun) has(arg string) bool {
	for _, a := range r.Args {
		if a == arg {
			return true
		}
	}
	return false
}

func (r sshRun) joined() string { return strings.Join(r.Args, " ") }

// fakeSSH stands in for ssh: it records each invocation (and asks the private agent which keys it
// held at that moment), and answers from onRun. Start opens the local port of a -L forward.
type fakeSSH struct {
	t     *testing.T
	procs *fakeProcs

	mu    sync.Mutex
	runs  []sshRun
	start []sshRun

	// onRun decides what a Run prints and returns. Default: the master's admin.conf for
	// `sudo cat`, nothing otherwise; a -N forward returns 0 at once.
	onRun func(r sshRun) (code int, stdout, stderr string)
	// startExit, when set, makes Start's ssh die at once with that code, after writing startLog.
	startExit *int
	startLog  string
	// startSilent makes Start's ssh run without ever listening (a tunnel that never comes up).
	startSilent bool
	nextPID     int
}

func newFakeSSH(t *testing.T, procs *fakeProcs) *fakeSSH {
	return &fakeSSH{t: t, procs: procs, nextPID: 4242}
}

func envSock(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "SSH_AUTH_SOCK="); ok {
			return v
		}
	}
	return ""
}

// agentKeys lists the comments of the keys the agent on sock holds right now.
func agentKeys(t *testing.T, sock string) []string {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Errorf("the key agent is not there while ssh runs: %v", err)
		return nil
	}
	defer conn.Close()
	keys, err := agent.NewClient(conn).List()
	if err != nil {
		t.Errorf("list the agent's keys: %v", err)
	}
	var out []string
	for _, k := range keys {
		out = append(out, k.Comment)
	}
	return out
}

func (f *fakeSSH) record(c sshx.Cmd) sshRun {
	r := sshRun{Args: append([]string(nil), c.Args...), Env: c.Env, Sock: envSock(c.Env), Stdin: c.Stdin}
	if r.Sock != "" {
		r.Keys = agentKeys(f.t, r.Sock)
	}
	return r
}

func (f *fakeSSH) Run(_ context.Context, c sshx.Cmd) (int, error) {
	r := f.record(c)
	f.mu.Lock()
	f.runs = append(f.runs, r)
	on := f.onRun
	f.mu.Unlock()
	code, out, errs := 0, "", ""
	switch {
	case on != nil:
		code, out, errs = on(r)
	case strings.HasSuffix(r.joined(), "sudo cat /etc/kubernetes/admin.conf"):
		out = adminConf
	}
	if c.Stdout != nil && out != "" {
		_, _ = c.Stdout.Write([]byte(out))
	}
	if c.Stderr != nil && errs != "" {
		_, _ = c.Stderr.Write([]byte(errs))
	}
	return code, nil
}

// localPort is the local port of the -L spec in args.
func localPort(args []string) int {
	for i, a := range args {
		if a == "-L" && i+1 < len(args) {
			p, _, _ := strings.Cut(args[i+1], ":")
			n, _ := strconv.Atoi(p)
			return n
		}
	}
	return 0
}

func (f *fakeSSH) Start(c sshx.Cmd) (sshx.Proc, error) {
	r := f.record(c)
	f.mu.Lock()
	f.start = append(f.start, r)
	f.nextPID++
	pid := f.nextPID
	exit, logText, silent := f.startExit, f.startLog, f.startSilent
	f.mu.Unlock()
	done := make(chan int, 1)
	if c.Stderr != nil && logText != "" {
		_, _ = c.Stderr.Write([]byte(logText))
	}
	if exit != nil {
		done <- *exit
		return sshx.Proc{PID: pid, Done: done}, nil
	}
	port := localPort(r.Args)
	f.procs.mu.Lock()
	f.procs.alive[pid] = port
	f.procs.mu.Unlock()
	if !silent {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return sshx.Proc{}, err
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		f.procs.mu.Lock()
		f.procs.onStop[pid] = func() { ln.Close() }
		f.procs.mu.Unlock()
		f.t.Cleanup(func() { ln.Close() })
	}
	return sshx.Proc{PID: pid, Done: done}, nil
}

func (f *fakeSSH) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs)
}

// fakeProcs is the other processes: the ones holding a port, and the detached forwards.
type fakeProcs struct {
	mu      sync.Mutex
	holders map[int][]forward.Holder
	alive   map[int]int // pid -> the local port of the forward it is
	onStop  map[int]func()
	stopped []int
	stopErr error
}

func newFakeProcs() *fakeProcs {
	return &fakeProcs{holders: map[int][]forward.Holder{}, alive: map[int]int{}, onStop: map[int]func(){}}
}

func (p *fakeProcs) ops() ProcOps {
	return ProcOps{
		Holders: func(port int) []forward.Holder {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.holders[port]
		},
		IsForward: func(pid, port int) bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			got, ok := p.alive[pid]
			return ok && got == port
		},
		Stop: func(pid int) error {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.stopped = append(p.stopped, pid)
			if p.stopErr != nil {
				return p.stopErr
			}
			delete(p.alive, pid)
			if f := p.onStop[pid]; f != nil {
				f()
			}
			return nil
		},
	}
}

func (p *fakeProcs) stoppedPIDs() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.stopped...)
}

// freePort is a local port nothing listens on right now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func noSecrets(t *testing.T, outs ...string) {
	t.Helper()
	for _, o := range outs {
		if strings.Contains(o, "PRIVATE KEY") || strings.Contains(o, "OPENSSH") {
			t.Fatalf("a private key is in the output: %q", o)
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
