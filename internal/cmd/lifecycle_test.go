package cmd

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/sshx"
)

// standInSSH is a program that is an `ssh` as far as /proc and the forward code can tell (its
// argv[0] is "ssh" and it carries the -L spec) and that listens on the forwarded local port
// the way ssh -L does once it has authenticated.
const standInSSH = `#!/bin/bash
exec -a ssh python3 -c '
import socket, sys
args = sys.argv[1:]
port = int(args[args.index("-L") + 1].split(":")[0])
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", port))
s.listen(5)
while True:
    c, _ = s.accept()
    c.close()
' "$@"
`

// A detached forward with real processes: it is its own process in its own session, it outlives
// the command that started it (and the key agent, which is gone by then), `list` finds it by
// reading /proc, and `stop` ends it, frees the port and forgets it.
func TestDetachedForwardLifecycleWithRealProcesses(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc")
	}
	bin := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(bin, []byte(standInSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.seed(e.good("p"))
	run := func(args ...string) (int, string, string) {
		return runWith(t, func(a *App) {
			a.ConfigPath, a.AgentDir, a.StateDir = e.path, e.agent, e.state
			a.Runner = sshx.ExecRunner{Binary: bin} // real exec; Procs stay the real ones
		}, args...)
	}

	port := freePort(t)
	code, out, errs := run("port-forward", fqdn, "--profile", "p", "--local-port", fmt.Sprint(port), "--detach", "-o", "json")
	res := mustJSON(t, out)
	if code != 0 {
		t.Fatalf("start: exit %d %q %q", code, out, errs)
	}
	pid := int(res["pid"].(float64))
	t.Cleanup(func() { _ = forward.Stop(pid, time.Second) })

	if !forward.Alive(pid) || !forward.IsForward(pid, port) || forward.IsForward(pid, port+1) {
		t.Fatalf("pid %d is not recognised as the forward on %d", pid, port)
	}
	if err := forward.CheckPort(port); err != forward.ErrBusy {
		t.Fatalf("the forward does not hold the port: %v", err)
	}
	if hs := forward.Holders(port); len(hs) != 1 || hs[0].PID != pid {
		t.Fatalf("holders of %d: %+v, want pid %d", port, hs, pid)
	}
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err != nil {
		t.Fatalf("the forward does not accept connections: %v", err)
	} else {
		conn.Close()
	}
	// the command that started it has returned and its key agent is gone, the forward carries on
	if left := agentDirsLeft(e); len(left) != 0 {
		t.Fatalf("agent left behind: %v", left)
	}
	time.Sleep(300 * time.Millisecond)
	if !forward.Alive(pid) {
		t.Fatal("the forward died with the command that started it")
	}

	// a second forward on the same port is refused (and the busy port's holder is named, not killed)
	code, _, errs = run("port-forward", fqdn, "--profile", "p", "--local-port", fmt.Sprint(port), "--detach")
	if code != ExitUsage || !strings.Contains(errs, fmt.Sprintf("pid %d (", pid)) || !forward.Alive(pid) {
		t.Fatalf("second forward: exit %d %q", code, errs)
	}

	code, out, _ = run("port-forward", "list", "-o", "json")
	if fw, _ := mustJSON(t, out)["forwards"].([]any); code != 0 || len(fw) != 1 || int(fw[0].(map[string]any)["pid"].(float64)) != pid {
		t.Fatalf("list: exit %d %q", code, out)
	}

	code, out, errs = run("port-forward", "stop", "-o", "json")
	if st, _ := mustJSON(t, out)["stopped"].([]any); code != 0 || len(st) != 1 {
		t.Fatalf("stop: exit %d %q %q", code, out, errs)
	}
	deadline := time.Now().Add(3 * time.Second)
	for forward.CheckPort(port) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the port is still held after stop")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if es, _ := (forward.Store{Dir: e.state}).Load(); len(es) != 0 {
		t.Fatalf("still recorded: %+v", es)
	}
	if code, out, _ := run("port-forward", "list", "-o", "json"); code != 0 || !strings.Contains(out, `"forwards": []`) {
		t.Fatalf("list after stop: %d %q", code, out)
	}
}
