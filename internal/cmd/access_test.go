package cmd

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glueops/gluekube-ssh/internal/forward"
	"github.com/glueops/gluekube-ssh/internal/kube"
	"github.com/glueops/gluekube-ssh/internal/sshx"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

const fqdn = "nonprod.foobar.example"

// agentDirsLeft lists what is left of key agents under the test's agent directory.
func agentDirsLeft(e *env) []string {
	ents, _ := os.ReadDir(e.agent)
	var out []string
	for _, d := range ents {
		out = append(out, d.Name())
	}
	return out
}

func kubeconfigPath(t *testing.T) string {
	return filepath.Join(t.TempDir(), ".kube", "config")
}

// ---- ssh -------------------------------------------------------------------------------------

func TestSSHCommandGoesThroughTheBastionWithTheClusterKeys(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	t.Setenv("SSH_AUTH_SOCK", "/users/own/agent.sock")
	e.ssh.onRun = func(sshRun) (int, string, string) { return 0, "node-1\n", "warning\n" }

	code, out, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "hostname")
	res := mustJSON(t, out)
	if code != 0 || res["exit_code"] != float64(0) || res["stdout"] != "node-1\n" || res["stderr"] != "warning\n" ||
		res["node"] != "m1" || res["role"] != "master" || res["cluster"] != fqdn || res["org"] != "foobar.example" || res["error"] != "" || res["truncated"] != false {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	noSecrets(t, out, errs)

	if len(e.ssh.runs) != 1 {
		t.Fatalf("%d ssh runs", len(e.ssh.runs))
	}
	r := e.ssh.runs[0]
	// the node, reached through the bastion's ProxyCommand; the command after the destination
	if got := r.joined(); !strings.Contains(got, "cluster@10.0.0.3 hostname") || !strings.Contains(got, "-W %h:%p cluster@203.0.113.9") || r.has("-A") {
		t.Fatalf("argv: %s", got)
	}
	if !r.has("BatchMode=yes") || r.has("-t") {
		t.Fatalf("a remote command must not ask for a password or a terminal: %v", r.Args)
	}
	// both keys were in the private agent while ssh ran, and ssh was pointed at that agent
	if strings.Join(r.Keys, ",") != "gluekube:k0,gluekube:k1" {
		t.Fatalf("keys in the agent: %v", r.Keys)
	}
	if !strings.Contains(r.joined(), "IdentityAgent="+r.Sock) || r.Sock == "/users/own/agent.sock" || strings.Count(strings.Join(r.Env, "\n"), "SSH_AUTH_SOCK=") != 1 {
		t.Fatalf("the user's agent was not replaced: sock %q env %v", r.Sock, r.Env)
	}
	// and afterwards the agent, its socket and its keys are gone
	if left := agentDirsLeft(e); len(left) != 0 {
		t.Fatalf("agent left behind: %v", left)
	}
	if fileExists(r.Sock) {
		t.Fatal("the agent socket is still there")
	}
}

// A key shared by the bastion and the node is fetched and added once.
func TestSharedKeyIsFetchedOnce(t *testing.T) {
	k, _ := testKeyPEM(t)
	d := defaultData(k, k)
	d.details["c2"] = strings.Replace(d.details["c2"], `"ssh_key_id":"k1"`, `"ssh_key_id":"k0"`, 1)
	e := newEnvData(t, d)
	e.seed(e.good("p"))
	if code, _, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "true"); code != 0 {
		t.Fatalf("exit %d %q", code, errs)
	}
	if d.sshCalls["k0"] != 1 || strings.Join(e.ssh.runs[0].Keys, ",") != "gluekube:k0" {
		t.Fatalf("fetched %d times, agent holds %v", d.sshCalls["k0"], e.ssh.runs[0].Keys)
	}
}

func TestSSHRemoteFailureIsOneObjectAndExit1(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	for _, tc := range []struct {
		name       string
		code       int
		wantErr    string
		wantStderr string
	}{
		{"remote status", 3, "status 3", "boom"},
		{"cannot connect", 255, "could not connect", "Permission denied (publickey)."},
		{"killed", 137, "signal 9", ""},
	} {
		e.ssh.onRun = func(sshRun) (int, string, string) { return tc.code, "partial\n", tc.wantStderr }
		code, out, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "false")
		res := mustJSON(t, out) // a second object (the error) would not parse
		if code != 1 || res["exit_code"] != float64(tc.code) || !strings.Contains(res["error"].(string), tc.wantErr) ||
			res["stdout"] != "partial\n" || res["stderr"] != tc.wantStderr {
			t.Errorf("%s: exit %d %q %q", tc.name, code, out, errs)
		}
	}
}

func TestSSHTextPassesOutputThroughAndShellExitIsNotAFailure(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.ssh.onRun = func(sshRun) (int, string, string) { return 0, "hello\n", "" }
	code, out, _ := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--", "echo", "hello")
	if code != 0 || out != "hello\n" {
		t.Fatalf("exit %d %q", code, out)
	}
	// a login shell: no BatchMode, stdin is the terminal, and `exit 3` in it is not a failure
	e.ssh.onRun = func(sshRun) (int, string, string) { return 3, "", "" }
	code, _, _ = e.runIn("", nil, "ssh", fqdn, "--profile", "p")
	r := e.ssh.runs[len(e.ssh.runs)-1]
	if code != 0 || r.has("BatchMode=yes") || r.Stdin == nil || r.Args[len(r.Args)-1] != "cluster@10.0.0.3" {
		t.Fatalf("shell: exit %d %v", code, r.Args)
	}
	// but ssh failing to connect is
	e.ssh.onRun = func(sshRun) (int, string, string) { return 255, "", "Permission denied (publickey)." }
	if code, _, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p"); code != 1 || !strings.Contains(errs, "could not connect") {
		t.Fatalf("exit %d %q", code, errs)
	}
	// --tty forces a terminal for a command
	e.ssh.onRun = nil
	e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--tty", "--", "sudo", "-i")
	if r := e.ssh.runs[len(e.ssh.runs)-1]; !r.has("-t") || r.has("BatchMode=yes") {
		t.Fatalf("%v", r.Args)
	}
}

func TestSSHPicksTheServer(t *testing.T) {
	d := defaultData("", "")
	k0, _ := testKeyPEM(t)
	k1, _ := testKeyPEM(t)
	d.keys = map[string]string{"k0": k0, "k1": k1, "kw": k1}
	d.details["c2"] = `{"id":"c2","name":"nonprod.foobar.example","status":"ready",
	  "bastion_server":{"hostname":"bastion","public_ip_address":"203.0.113.9","ssh_key_id":"k0"},
	  "node_pools":[{"servers":[
	    {"role":"worker","hostname":"w1","private_ip_address":"10.0.1.1","ssh_key_id":"kw"},
	    {"role":"master","hostname":"m1","private_ip_address":"10.0.0.3","ssh_key_id":"k1"},
	    {"role":"MASTER","hostname":"m2","public_ip_address":"198.51.100.7","private_ip_address":"N/A","ssh_key_id":"k1"}]}]}`
	e := newEnvData(t, d)
	e.seed(e.good("p"))
	last := func() string { return e.ssh.runs[len(e.ssh.runs)-1].joined() }

	e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "id")
	if !strings.Contains(last(), "cluster@10.0.0.3 id") {
		t.Fatalf("default is the first master (not the worker listed before it): %s", last())
	}
	e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--node", "w1", "-o", "json", "--", "id")
	if !strings.Contains(last(), "cluster@10.0.1.1 id") {
		t.Fatalf("--node: %s", last())
	}
	// private address "N/A" falls back to the public one
	e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--node", "m2", "-o", "json", "--", "id")
	if !strings.Contains(last(), "cluster@198.51.100.7 id") {
		t.Fatalf("public fallback: %s", last())
	}
	// the bastion itself: one direct hop, only its own key
	e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--bastion", "-o", "json", "--", "id")
	r := e.ssh.runs[len(e.ssh.runs)-1]
	if strings.Contains(r.joined(), "ProxyCommand") || !strings.Contains(r.joined(), "cluster@203.0.113.9 id") || strings.Join(r.Keys, ",") != "gluekube:k0" {
		t.Fatalf("bastion: %v keys %v", r.Args, r.Keys)
	}
	// unknown node: the nodes are listed
	n := len(e.ssh.runs)
	code, out, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--node", "nope", "-o", "json", "--", "id")
	if code != 1 || !strings.Contains(errs, "w1, m1, m2") || mustJSON(t, out)["error"] == nil || len(e.ssh.runs) != n {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
}

func TestSSHUsageErrorsRunNothing(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	for name, args := range map[string][]string{
		"command without --":        {"ssh", fqdn, "uname"},
		"two clusters":              {"ssh", fqdn, "other", "--", "id"},
		"nothing before --":         {"ssh", "--", "id"},
		"-o json without a command": {"ssh", fqdn, "-o", "json"},
		"--node and --bastion":      {"ssh", fqdn, "--node", "m1", "--bastion"},
		"--tty with -o json":        {"ssh", fqdn, "--tty", "-o", "json", "--", "id"},
		"no cluster":                {"ssh"},
	} {
		code, out, _ := e.runIn("", nil, append(args, "--profile", "p")...)
		if code != ExitUsage || (!strings.Contains(strings.Join(args, " "), "-o json") && out != "") {
			t.Errorf("%s: exit %d out %q, want exit 2", name, code, out)
		}
	}
	if n := e.ssh.runCount(); n != 0 {
		t.Fatalf("%d ssh runs for usage errors", n)
	}
	// `-o json` after -- belongs to the remote command, not to us
	e.ssh.onRun = func(sshRun) (int, string, string) { return 0, "", "" }
	if code, out, _ := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "--", "tool", "-o", "json"); code != 0 || out != "" {
		t.Fatalf("exit %d %q", code, out)
	}
	if r := e.ssh.runs[0]; r.Args[len(r.Args)-3] != "tool" || r.Args[len(r.Args)-1] != "json" {
		t.Fatalf("%v", r.Args)
	}
}

// An address from the API that could reach a shell is refused before anything runs.
func TestSSHRefusesUnusableAddresses(t *testing.T) {
	for name, tc := range map[string]struct{ from, to, want string }{
		"hostile node address": {`"private_ip_address":"10.0.0.3"`, `"private_ip_address":"10.0.0.3;reboot"`, "unexpected characters"},
		"hostile bastion":      {`"public_ip_address":"203.0.113.9"`, `"public_ip_address":"1.2.3.4 -oProxyCommand=x"`, "unexpected characters"},
		"node without address": {`"private_ip_address":"10.0.0.3"`, `"private_ip_address":"N/A"`, "no usable address"},
		"no bastion":           {`"bastion_server":{"hostname":"bastion","status":"ready","public_ip_address":"203.0.113.9","private_ip_address":"10.0.0.2","ssh_key_id":"k0"},`, ``, "no bastion"},
		"bastion without IP":   {`"public_ip_address":"203.0.113.9"`, `"public_ip_address":""`, "no bastion"},
	} {
		k0, _ := testKeyPEM(t)
		d := defaultData(k0, k0)
		if !strings.Contains(d.details["c2"], tc.from) {
			t.Fatalf("%s: fixture has no %q", name, tc.from)
		}
		d.details["c2"] = strings.Replace(d.details["c2"], tc.from, tc.to, 1)
		e := newEnvData(t, d)
		e.seed(e.good("p"))
		code, _, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "id")
		if code != 1 || !strings.Contains(errs, tc.want) || e.ssh.runCount() != 0 || len(agentDirsLeft(e)) != 0 {
			t.Errorf("%s: exit %d %q runs %d agents %v", name, code, errs, e.ssh.runCount(), agentDirsLeft(e))
		}
	}
}

func TestKeyProblemsStopBeforeSSHAndLeaveNothingBehind(t *testing.T) {
	k0, _ := testKeyPEM(t)
	for name, tc := range map[string]struct {
		keys map[string]string
		want string
	}{
		"key not revealable": {map[string]string{"k0": k0, "k1": ""}, "load the ssh key of m1"},
		"key missing":        {map[string]string{"k0": k0}, "load the ssh key of m1"},
		"not a private key":  {map[string]string{"k0": k0, "k1": "-----BEGIN OPENSSH PRIVATE KEY-----\nc2VjcmV0\n-----END OPENSSH PRIVATE KEY-----\n"}, "ssh key k1 of m1"},
	} {
		d := defaultData("", "")
		d.keys = tc.keys
		e := newEnvData(t, d)
		e.seed(e.good("p"))
		code, out, errs := e.runIn("", nil, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "id")
		if code != 1 || !strings.Contains(errs, tc.want) || e.ssh.runCount() != 0 || len(agentDirsLeft(e)) != 0 {
			t.Errorf("%s: exit %d %q runs %d agents %v", name, code, errs, e.ssh.runCount(), agentDirsLeft(e))
		}
		noSecrets(t, out, errs)
		if strings.Contains(out+errs, "c2VjcmV0") {
			t.Errorf("%s: key material in the output", name)
		}
	}
}

func TestSSHNotInstalledIsAnError(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.runIn("", nil) // warm nothing
	code, out, errs := runWith(t, func(a *App) {
		a.ConfigPath, a.AgentDir, a.StateDir = e.path, e.agent, e.state
		a.Runner = sshx.ExecRunner{Binary: "no-such-ssh-binary"}
	}, "ssh", fqdn, "--profile", "p", "-o", "json", "--", "id")
	if code != 1 || !strings.Contains(errs, "run ssh") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if left := agentDirsLeft(e); len(left) != 0 {
		t.Fatalf("agent left behind: %v", left)
	}
}

// ---- kubeconfig ------------------------------------------------------------------------------

func TestKubeconfigFetchesAndWritesPrivately(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	path := kubeconfigPath(t)
	code, out, errs := e.runIn("", nil, "kubeconfig", fqdn, "--profile", "p", "--kubeconfig", path, "--local-port", "16443", "-o", "json")
	res := mustJSON(t, out)
	if code != 0 || res["kubeconfig"] != path || res["server"] != "https://127.0.0.1:16443" || res["backup"] != "" || res["node"] != "m1" {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "server: https://127.0.0.1:16443") || strings.Contains(string(b), "10.0.0.3") || !strings.Contains(string(b), "Q0VSVA==") {
		t.Fatalf("kubeconfig:\n%s", b)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Dir(path)); st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	// fetched with no terminal (a PTY would let a banner into the file), from the node, as root
	r := e.ssh.runs[0]
	if !r.has("BatchMode=yes") || r.has("-t") || !strings.HasSuffix(r.joined(), "cluster@10.0.0.3 sudo cat /etc/kubernetes/admin.conf") {
		t.Fatalf("%v", r.Args)
	}
	noSecrets(t, out, errs)
}

func TestKubeconfigReplacesOnlyWhatIsOursWithoutAsking(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	path := kubeconfigPath(t)
	args := []string{"kubeconfig", fqdn, "--profile", "p", "--kubeconfig", path, "-o", "json"}
	if code, _, errs := e.runIn("", nil, args...); code != 0 {
		t.Fatalf("exit %d %q", code, errs)
	}
	// the file an earlier run wrote is ours: replaced with no prompt, no backup, no terminal needed
	code, out, _ := e.runIn("", nil, args...)
	if code != 0 || mustJSON(t, out)["backup"] != "" {
		t.Fatalf("exit %d %q", code, out)
	}
	if baks, _ := filepath.Glob(path + ".bak-*"); len(baks) != 0 {
		t.Fatalf("backups: %v", baks)
	}
}

func TestKubeconfigAsksBeforeReplacingSomeoneElsesFile(t *testing.T) {
	const mine = "apiVersion: v1\nkind: Config\nclusters:\n- name: prod-eks\n  cluster:\n    server: https://eks.example\n"
	e := newEnv(t)
	e.seed(e.good("p"))
	path := kubeconfigPath(t)
	reset := func() {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(mine), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"kubeconfig", fqdn, "--profile", "p", "--kubeconfig", path, "-o", "json"}
	unchanged := func() bool { b, _ := os.ReadFile(path); return string(b) == mine }

	// no terminal: refused before any network work, file untouched
	reset()
	n := e.ssh.runCount()
	if code, _, errs := e.runIn("", nil, args...); code != ExitUsage || !strings.Contains(errs, "--yes") || !unchanged() || e.ssh.runCount() != n {
		t.Fatalf("no terminal: exit %d %q", code, errs)
	}
	if len(e.data.sshCalls) != 0 {
		t.Fatalf("keys were fetched before the question: %v", e.data.sshCalls)
	}
	// declined: exit 3, untouched
	pr := &ui.Script{Answers: []string{"no"}}
	if code, _, _ := e.runIn("", pr, args...); code != ExitDeclined || !unchanged() || len(pr.Asked) != 1 || !strings.Contains(pr.Asked[0], path) {
		t.Fatalf("declined: exit %d asked %v", code, pr.Asked)
	}
	// the environment does not approve
	t.Setenv("GLUEKUBE_SSH_YES", "1")
	if code, _, _ := e.runIn("", nil, args...); code != ExitUsage || !unchanged() {
		t.Fatalf("env: exit %d", code)
	}
	// yes at a terminal, and --yes without one: replaced, with a private copy kept
	for _, tc := range []struct {
		pr   ui.Prompter
		args []string
	}{{&ui.Script{Answers: []string{"yes"}}, args}, {nil, append(append([]string(nil), args...), "--yes")}} {
		reset()
		code, out, errs := e.runIn("", tc.pr, tc.args...)
		backup, _ := mustJSON(t, out)["backup"].(string)
		if code != 0 || backup == "" || !strings.HasPrefix(backup, path+".bak-") {
			t.Fatalf("exit %d %q %q", code, out, errs)
		}
		if b, _ := os.ReadFile(backup); string(b) != mine {
			t.Fatalf("backup content %q", b)
		}
		if st, _ := os.Stat(backup); st.Mode().Perm() != 0o600 {
			t.Fatalf("backup mode %v", st.Mode().Perm())
		}
		if b, _ := os.ReadFile(path); !kube.Ours(b) {
			t.Fatalf("not replaced:\n%s", b)
		}
		os.Remove(backup)
	}
	// text that is not a kubeconfig at all counts as someone else's
	if err := os.WriteFile(path, []byte("not yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.runIn("", nil, args...); code != ExitUsage {
		t.Fatalf("garbage file: exit %d", code)
	}
}

// What comes back over ssh is checked: a banner or an error is never written over a kubeconfig.
func TestKubeconfigFailuresLeaveTheFileAlone(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	path := kubeconfigPath(t)
	args := []string{"kubeconfig", fqdn, "--profile", "p", "--kubeconfig", path, "-o", "json"}
	if code, _, errs := e.runIn("", nil, args...); code != 0 {
		t.Fatalf("setup: %d %q", code, errs)
	}
	before, _ := os.ReadFile(path)

	for name, tc := range map[string]struct {
		code      int
		out, errs string
		want      string
	}{
		"ssh fails":      {255, "", "Permission denied (publickey).\n", "ssh exited 255: Permission denied (publickey)."},
		"sudo fails":     {1, "", "sudo: a password is required\n", "sudo: a password is required"},
		"banner":         {0, "Welcome to Debian\n", "", "not usable"},
		"empty":          {0, "", "", "is empty"},
		"another config": {0, strings.Replace(adminConf, "name: kubernetes\ncontexts", "name: other\ncontexts", 1), "", `no cluster named "kubernetes"`},
	} {
		e.ssh.onRun = func(sshRun) (int, string, string) { return tc.code, tc.out, tc.errs }
		code, out, errs := e.runIn("", nil, args...)
		after, _ := os.ReadFile(path)
		if code != 1 || !strings.Contains(errs, tc.want) || string(after) != string(before) || mustJSON(t, out)["error"] == nil {
			t.Errorf("%s: exit %d %q %q", name, code, out, errs)
		}
		if tmp, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".kubeconfig-*")); len(tmp) != 0 {
			t.Errorf("%s: temp files %v", name, tmp)
		}
	}
}

func TestKubeconfigUsageErrors(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	for _, args := range [][]string{
		{"kubeconfig"},
		{"kubeconfig", fqdn, "extra"},
		{"kubeconfig", "  "},
		{"kubeconfig", fqdn, "--local-port", "0"},
		{"kubeconfig", fqdn, "--local-port", "70000"},
		{"kubeconfig", fqdn, "--detach"}, // not a flag of this command
	} {
		if code, _, _ := e.runIn("", nil, append(args, "--profile", "p", "--kubeconfig", kubeconfigPath(t))...); code != ExitUsage {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if e.ssh.runCount() != 0 {
		t.Fatal("ssh ran for a usage error")
	}
}

// ---- kubectl and port-forward ----------------------------------------------------------------

func TestKubectlDetachStartsAForwardAndRecordsIt(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	path, port := kubeconfigPath(t), freePort(t)
	code, out, errs := e.runIn("", nil, "kubectl", fqdn, "--profile", "p", "--kubeconfig", path, "--local-port", fmt.Sprint(port), "--detach", "-o", "json")
	res := mustJSON(t, out)
	if code != 0 || res["pid"] != float64(4243) || res["local_port"] != float64(port) || res["server"] != fmt.Sprintf("https://127.0.0.1:%d", port) ||
		res["node"] != "m1" || res["cluster"] != fqdn || res["kubeconfig"] != path {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	noSecrets(t, out, errs)
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), fmt.Sprintf("server: https://127.0.0.1:%d", port)) {
		t.Fatalf("kubeconfig not pointed at the forward:\n%s", b)
	}
	// the forward: local port -> the master's API server, failing fast, never asking, own session
	if len(e.ssh.start) != 1 {
		t.Fatalf("%d starts", len(e.ssh.start))
	}
	r := e.ssh.start[0]
	if !r.has("-N") || !r.has("ExitOnForwardFailure=yes") || !r.has("BatchMode=yes") || !strings.Contains(r.joined(), fmt.Sprintf("-L %d:localhost:6443 cluster@10.0.0.3", port)) ||
		strings.Join(r.Keys, ",") != "gluekube:k0,gluekube:k1" {
		t.Fatalf("%v keys %v", r.Args, r.Keys)
	}
	// recorded, with a private log, and the agent is gone (ssh authenticated before the port came up)
	es, _ := forward.Store{Dir: e.state}.Load()
	if len(es) != 1 || es[0].PID != 4243 || es[0].LocalPort != port || es[0].Cluster != fqdn || es[0].Node != "m1" {
		t.Fatalf("%+v", es)
	}
	if st, err := os.Stat(es[0].Log); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("log: %v %v", st, err)
	}
	if left := agentDirsLeft(e); len(left) != 0 {
		t.Fatalf("agent left behind: %v", left)
	}

	// list shows it; stop ends it and forgets it
	code, out, _ = e.runIn("", nil, "port-forward", "list", "-o", "json")
	if fw, _ := mustJSON(t, out)["forwards"].([]any); code != 0 || len(fw) != 1 {
		t.Fatalf("list: exit %d %q", code, out)
	}
	code, out, _ = e.runIn("", nil, "port-forward", "stop", "-o", "json")
	st, _ := mustJSON(t, out)["stopped"].([]any)
	if code != 0 || len(st) != 1 || fmt.Sprint(e.procs.stoppedPIDs()) != "[4243]" {
		t.Fatalf("stop: exit %d %q stopped %v", code, out, e.procs.stoppedPIDs())
	}
	if es, _ := (forward.Store{Dir: e.state}).Load(); len(es) != 0 {
		t.Fatalf("still recorded: %+v", es)
	}
	if code, out, _ := e.runIn("", nil, "port-forward", "list", "-o", "json"); code != 0 || !strings.Contains(out, `"forwards": []`) {
		t.Fatalf("list after stop: %d %q", code, out)
	}
}

func TestDetachedForwardThatDiesOrNeverComesUpIsAnError(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	args := func(port int) []string {
		return []string{"port-forward", fqdn, "--profile", "p", "--local-port", fmt.Sprint(port), "--detach", "-o", "json"}
	}
	// ssh exits at once: its log is in the error, nothing is recorded
	exit := 255
	e.ssh.startExit, e.ssh.startLog = &exit, "bind [127.0.0.1]:7000: Address already in use\n"
	code, out, errs := e.runIn("", nil, args(freePort(t))...)
	if code != 1 || !strings.Contains(errs, "exited (255)") || !strings.Contains(errs, "Address already in use") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("died: exit %d %q %q", code, out, errs)
	}
	// ssh runs but the port never opens: gives up and stops it
	e.ssh.startExit, e.ssh.startSilent = nil, true
	e2 := e
	code, _, errs = runWith(t, func(a *App) {
		a.ConfigPath, a.Runner, a.AgentDir, a.StateDir, a.Procs = e2.path, e2.ssh, e2.agent, e2.state, e2.procs.ops()
		a.ForwardWait = 400 * 1e6 // 400ms
	}, args(freePort(t))...)
	if code != 1 || !strings.Contains(errs, "did not come up") || len(e.procs.stoppedPIDs()) != 1 {
		t.Fatalf("silent: exit %d %q stopped %v", code, errs, e.procs.stoppedPIDs())
	}
	if es, _ := (forward.Store{Dir: e.state}).Load(); len(es) != 0 {
		t.Fatalf("a failed forward was recorded: %+v", es)
	}
	if left := agentDirsLeft(e); len(left) != 0 {
		t.Fatalf("agent left behind: %v", left)
	}
}

func TestForegroundForward(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	path, port := kubeconfigPath(t), freePort(t)
	args := []string{"kubectl", fqdn, "--profile", "p", "--kubeconfig", path, "--local-port", fmt.Sprint(port)}
	fwd := func(code int, stderr string) {
		e.ssh.onRun = func(r sshRun) (int, string, string) {
			if r.has("-N") {
				return code, "", stderr
			}
			return 0, adminConf, ""
		}
	}
	// Ctrl-C / SIGTERM is how it ends: success, with the kubeconfig written and the forward argv right
	for _, c := range []int{0, 130, 143} {
		fwd(c, "")
		code, out, errs := e.runIn("", nil, args...)
		if code != 0 || out != "" || !strings.Contains(errs, "Port forward closed.") {
			t.Fatalf("ssh %d: exit %d %q %q", c, code, out, errs)
		}
	}
	runs := e.ssh.runs
	last := runs[len(runs)-1]
	if !last.has("-N") || !last.has("ExitOnForwardFailure=yes") || !strings.Contains(last.joined(), fmt.Sprintf("-L %d:localhost:6443", port)) {
		t.Fatalf("%v", last.Args)
	}
	if b, _ := os.ReadFile(path); !kube.Ours(b) {
		t.Fatalf("kubeconfig:\n%s", b)
	}
	// ssh failing at once is "could not start", with its stderr
	fwd(255, "bind: Address already in use\n")
	code, _, errs := e.runIn("", nil, args...)
	if code != 1 || !strings.Contains(errs, "failed to start") || !strings.Contains(errs, "Address already in use") {
		t.Fatalf("exit %d %q", code, errs)
	}
	// no JSON form for a forward that blocks, and nothing is touched for it
	n := e.ssh.runCount()
	if code, out, _ := e.runIn("", nil, append(args, "-o", "json")...); code != ExitUsage || !strings.Contains(out, "--detach") || e.ssh.runCount() != n {
		t.Fatalf("exit %d %q", code, out)
	}
	if code, _, _ := e.runIn("", nil, "port-forward", fqdn, "--profile", "p", "-o", "json"); code != ExitUsage {
		t.Fatalf("port-forward -o json: exit %d", code)
	}
	// port-forward alone writes no kubeconfig
	other := kubeconfigPath(t)
	fwd(0, "")
	if code, _, _ := e.runIn("", nil, "port-forward", fqdn, "--profile", "p", "--local-port", fmt.Sprint(port)); code != 0 || fileExists(other) {
		t.Fatalf("exit %d", code)
	}
}

func TestBusyLocalPort(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port
	args := []string{"kubectl", fqdn, "--profile", "p", "--kubeconfig", kubeconfigPath(t), "--local-port", fmt.Sprint(port), "--detach", "-o", "json"}
	e.ssh.startSilent = false

	// held by someone unknown (or by this very process): never killed, says how to avoid it
	for name, hs := range map[string][]forward.Holder{"unknown": nil, "ourselves": {{PID: os.Getpid(), Comm: "test"}}} {
		e.procs.holders[port] = hs
		code, out, errs := e.runIn("", nil, args...)
		if code != 1 || !strings.Contains(errs, "cannot be identified") || !strings.Contains(errs, "--local-port") || mustJSON(t, out)["error"] == nil ||
			len(e.procs.stoppedPIDs()) != 0 || len(e.ssh.start) != 0 {
			t.Fatalf("%s: exit %d %q %q", name, code, out, errs)
		}
	}

	// held by a known process: named, and stopped only after a yes
	e.procs.holders[port] = []forward.Holder{{PID: 777, Comm: "kubectl"}}
	e.procs.onStop[777] = func() { ln.Close() }
	if code, _, errs := e.runIn("", nil, args...); code != ExitUsage || !strings.Contains(errs, "pid 777 (kubectl)") || !strings.Contains(errs, "--yes") || len(e.procs.stoppedPIDs()) != 0 {
		t.Fatalf("no terminal: exit %d %q", code, errs)
	}
	pr := &ui.Script{Answers: []string{"no"}}
	if code, _, _ := e.runIn("", pr, args...); code != ExitDeclined || len(e.procs.stoppedPIDs()) != 0 || len(e.ssh.start) != 0 {
		t.Fatalf("declined: exit %d", code)
	}
	if code, out, errs := e.runIn("", nil, append(args, "--yes")...); code != 0 || fmt.Sprint(e.procs.stoppedPIDs()) != "[777]" {
		t.Fatalf("--yes: exit %d %q %q stopped %v", code, out, errs, e.procs.stoppedPIDs())
	}
}

// A typo in the cluster (or a failed fetch) must come first: it used to stop the process that held the
// port, then fail with "cluster not found" (`port-forward stpo -y` killed a working forward).
func TestHolderOfThePortIsOnlyStoppedOnceTheClusterIsKnown(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	ln, err := net.Listen("tcp", "127.0.0.1:0") // the port really is held
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port
	e.procs.holders[port] = []forward.Holder{{PID: 777, Comm: "ssh"}}
	for _, cmd := range []string{"kubectl", "port-forward"} {
		pr := &ui.Script{}
		code, _, errs := e.runIn("", pr, cmd, "no.such.cluster.example", "--profile", "p", "--local-port", fmt.Sprint(port), "--detach", "--yes")
		if code != 1 || len(e.procs.stoppedPIDs()) != 0 || !strings.Contains(errs, "not found") || len(pr.Asked) != 0 {
			t.Fatalf("%s: exit %d, stopped %v, asked %v: %q", cmd, code, e.procs.stoppedPIDs(), pr.Asked, errs)
		}
	}
	// a fetch that fails does not stop it either
	e.ssh.onRun = func(sshRun) (int, string, string) { return 255, "", "connection refused" }
	if code, _, _ := e.runIn("", nil, "kubectl", fqdn, "--profile", "p", "--local-port", fmt.Sprint(port), "--detach", "--yes", "--kubeconfig", kubeconfigPath(t)); code != 1 || len(e.procs.stoppedPIDs()) != 0 {
		t.Fatalf("failed fetch: exit %d, stopped %v", code, e.procs.stoppedPIDs())
	}
}

func TestStopFailureIsReported(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	port := freePort(t)
	if code, _, errs := e.runIn("", nil, "port-forward", fqdn, "--profile", "p", "--local-port", fmt.Sprint(port), "--detach"); code != 0 {
		t.Fatalf("start: %d %q", code, errs)
	}
	e.procs.stopErr = fmt.Errorf("operation not permitted")
	code, _, errs := e.runIn("", nil, "port-forward", "stop")
	if code != 1 || !strings.Contains(errs, "operation not permitted") {
		t.Fatalf("exit %d %q", code, errs)
	}
	// still recorded: it is still running
	if es, _ := (forward.Store{Dir: e.state}).Load(); len(es) != 1 {
		t.Fatalf("%+v", es)
	}
	// a recorded pid that is no longer our ssh is dropped, never signalled
	e.procs.stopErr = nil
	e.procs.mu.Lock()
	e.procs.alive = map[int]int{}
	e.procs.mu.Unlock()
	before := len(e.procs.stoppedPIDs())
	code, out, _ := e.runIn("", nil, "port-forward", "stop", "-o", "json")
	stale, _ := mustJSON(t, out)["stale"].([]any)
	if code != 0 || len(stale) != 1 || len(e.procs.stoppedPIDs()) != before {
		t.Fatalf("exit %d %q", code, out)
	}
}

func TestStopSelectors(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	st := forward.Store{Dir: e.state}
	for i, c := range []string{"a.example", "b.example"} {
		port := 7000 + i
		e.procs.alive[100+i] = port
		if err := st.Add(forward.Entry{PID: 100 + i, LocalPort: port, Cluster: c, Node: "m1"}); err != nil {
			t.Fatal(err)
		}
	}
	if code, _, _ := e.runIn("", nil, "port-forward", "stop", "a.example"); code != 0 || fmt.Sprint(e.procs.stoppedPIDs()) != "[100]" {
		t.Fatalf("by cluster: %v", e.procs.stoppedPIDs())
	}
	if code, _, _ := e.runIn("", nil, "port-forward", "stop", "--local-port", "9999"); code != 0 || len(e.procs.stoppedPIDs()) != 1 {
		t.Fatalf("no match: %v", e.procs.stoppedPIDs())
	}
	if es, _ := st.Load(); len(es) != 1 || es[0].Cluster != "b.example" {
		t.Fatalf("%+v", es)
	}
	if code, _, _ := e.runIn("", nil, "port-forward", "stop", "--local-port", "7001"); code != 0 || fmt.Sprint(e.procs.stoppedPIDs()) != "[100 101]" {
		t.Fatalf("by port: %v", e.procs.stoppedPIDs())
	}
}

// ---- the old command line --------------------------------------------------------------------

func TestLegacyArgs(t *testing.T) {
	for name, tc := range map[string]struct {
		in, want []string
	}{
		"kubectl":              {[]string{"--profile", "nonprod", "--cluster", "a.b", "--kubectl"}, []string{"kubectl", "a.b", "--profile", "nonprod"}},
		"ansible + org":        {[]string{"--profile", "p", "--cluster", "a.b", "--ansible", "--org", "o.example"}, []string{"ansible", "a.b", "--profile", "p", "--org", "o.example"}},
		"= form":               {[]string{"--profile=p", "--cluster=a.b", "--org=o", "--kubectl"}, []string{"kubectl", "a.b", "--profile", "p", "--org", "o"}},
		"any order":            {[]string{"--kubectl", "--cluster", "a.b", "--profile", "p"}, []string{"kubectl", "a.b", "--profile", "p"}},
		"new flags pass":       {[]string{"--profile", "p", "--cluster", "a.b", "--kubectl", "--yes", "-o", "json", "--detach"}, []string{"kubectl", "a.b", "--profile", "p", "--yes", "-o", "json", "--detach"}},
		"not legacy: new form": {[]string{"kubectl", "a.b", "--profile", "p"}, []string{"kubectl", "a.b", "--profile", "p"}},
		"not legacy: -o json, then a remote command with --cluster": {[]string{"-o", "json", "ssh", "a.b", "--", "kubectl", "--cluster=foo"}, []string{"-o", "json", "ssh", "a.b", "--", "kubectl", "--cluster=foo"}},
		"words after -- are the remote command's":                   {[]string{"--profile", "p", "--cluster", "a.b", "--ansible", "--", "--kubectl", "x"}, []string{"ansible", "a.b", "--profile", "p", "--", "--kubectl", "x"}},
		"not legacy: a command after --":                            {[]string{"ssh", "a.b", "--", "--kubectl"}, []string{"ssh", "a.b", "--", "--kubectl"}},
		"not legacy: version":                                       {[]string{"-o", "json", "version"}, []string{"-o", "json", "version"}},
		"not legacy: help":                                          {[]string{"--help"}, []string{"--help"}},
		"not legacy: profile only":                                  {[]string{"--profile", "p"}, []string{"--profile", "p"}},
		"no args":                                                   nil2(),
	} {
		got, err := legacyArgs(tc.in)
		if err != nil || strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
	for name, in := range map[string][]string{
		"both actions":       {"--profile", "p", "--cluster", "a.b", "--kubectl", "--ansible"},
		"cluster, no action": {"--profile", "p", "--cluster", "a.b"},
		"action, no cluster": {"--profile", "p", "--kubectl"},
		"no profile":         {"--cluster", "a.b", "--kubectl"},
		"missing value":      {"--profile", "p", "--cluster"},
		"value is a flag":    {"--profile", "--cluster", "a.b", "--kubectl"},
		"empty value":        {"--profile", "p", "--cluster", "", "--kubectl"},
	} {
		if got, err := legacyArgs(in); err == nil {
			t.Errorf("%s: accepted: %q", name, got)
		}
	}
}

func nil2() struct{ in, want []string } { return struct{ in, want []string }{} }

// The old headless form still works end to end, and its mistakes are usage errors (exit 2, not 1).
func TestLegacyFormRunsTheSubcommand(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("nonprod"))
	path, port := kubeconfigPath(t), freePort(t)
	code, out, errs := e.runIn("", nil, "--profile", "nonprod", "--cluster", fqdn, "--kubectl", "--org", "foobar.example",
		"--kubeconfig", path, "--local-port", fmt.Sprint(port), "--detach", "-o", "json")
	if res := mustJSON(t, out); code != 0 || res["cluster"] != fqdn || res["local_port"] != float64(port) {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if b, _ := os.ReadFile(path); !kube.Ours(b) {
		t.Fatal("no kubeconfig")
	}
	code, out, errs = e.runIn("", nil, "--profile", "nonprod", "--cluster", fqdn, "-o", "json")
	if code != ExitUsage || !strings.Contains(errs, "needs an action") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
}
