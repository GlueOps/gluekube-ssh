package ansible

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Boots the REAL pinned Ansible image against a mock AutoGlue API and checks the contract with
// the real ansible: the inventory is accepted, the config and keys land in the tmpfs ~/.ssh, the
// secrets are scrubbed, the prompt and helpers exist. Opt-in: GLUEKUBE_TEST_DOCKER=1 (needs docker
// and, the first time, the ~300 MB image).
//
//	GLUEKUBE_TEST_DOCKER=1 go test ./internal/ansible -run RealImage -v
func TestRealImageShell(t *testing.T) {
	if os.Getenv("GLUEKUBE_TEST_DOCKER") != "1" {
		t.Skip("set GLUEKUBE_TEST_DOCKER=1 to run (needs docker)")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("no docker")
	}
	// the container reaches the mock through the bridge gateway
	gw := "172.17.0.1"
	if out, err := exec.Command(docker, "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		gw = strings.TrimSpace(string(out))
	}
	api := newMockAPIAt(t, "0.0.0.0:0")
	u, _ := url.Parse(api.srv.URL)
	_, port, _ := net.SplitHostPort(u.Host)
	endpoint := "http://" + net.JoinHostPort(gw, port)

	// the null-role, null-hostname server is deliberate: clusters mid-provision carry them
	s := build(t, shellCluster, Options{})
	// run returns the exit status and the output; split, stdout and stderr apart
	var lastStderr string
	run := func(r Run, stdin string) (int, string) {
		t.Helper()
		r.Endpoint, r.OrgID = endpoint, "org-123"
		args, err := s.DockerArgs(r)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, docker, args...)
		cmd.Env = DockerEnv(os.Environ(), "test-api-key")
		cmd.Stdin = strings.NewReader(stdin)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err = cmd.Run()
		lastStderr = stderr.String()
		out := stdout.String() + stderr.String() // for the banner run both streams are the terminal
		if r.Quiet {
			out = stdout.String()
		}
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, out
	}

	code, out := run(Run{}, `ansible-inventory --graph 2>&1
ansible-inventory --host master-1
ansible masters --list-hosts
cat ~/.ssh/config
stat -c '%a %n' ~/.ssh/gluekube_* && cat ~/.ssh/gluekube_0
df ~/.ssh | tail -1
env | grep -q '^AUTOGLUE_API_KEY=' || echo "api key scrubbed"
pwd
bash -ic 'echo "PS1=$PS1"; for h in raw inv pycheck gkhelp; do echo "helper:$h=$(type -t "$h")"; done' 2>/dev/null
bash -ic 'gkhelp' 2>/dev/null | grep -c "Explore (read-only):" | sed 's/^/gkhelp-sections=/'
`)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{
		"GlueKube Ansible shell - prod.acme",
		"@bastions:", "@masters:", "@workers:", "|--master-1", "|--worker-1",
		`"ansible_host": "10.0.0.11"`, "ProxyJump=cluster@203.0.113.10", "ControlPath=~/.ssh/cm-%C",
		"hosts (1):", "master-1",
		"ControlMaster auto", "600 /home/ansible/.ssh/gluekube_0", "BEGIN FAKE key-bastion",
		"\ntmpfs ", "api key scrubbed", "\n/home/ansible\n",
		"PS1=", "helper:raw=function", "helper:inv=alias", "helper:pycheck=function", "helper:gkhelp=function", "gkhelp-sections=1",
		"could not pre-open the shared bastion connection", // the pre-warm targets a TEST-NET bastion: it degrades with a note
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not in the output", want)
		}
	}
	for _, bad := range []string{"WARNING: could not fetch", "Found both group and host", "Nodes have no python3", "Shortcuts:", "Traceback"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q is in the output", bad)
		}
	}
	if n := strings.Count(s.SSHConfig, "IdentityFile"); n != 2 {
		t.Errorf("%d IdentityFile lines", n)
	}
	api.mu.Lock()
	reqs := strings.Join(api.reqs, "\n")
	api.mu.Unlock()
	if !strings.Contains(reqs, "key=test-api-key org=org-123") || strings.Count(reqs, "reveal=true") != 2 {
		t.Errorf("mock API saw:\n%s", reqs)
	}

	// a command given on the command line: stdout is only its output, even with the real ansible
	code, out = run(Run{Quiet: true}, "ansible-inventory --graph --vars 2>/dev/null | head -n 3\n")
	if code != 0 || out != "@all:\n  |--@ungrouped:\n  |--@bastions:\n" || strings.Contains(lastStderr, "GlueKube Ansible shell") {
		t.Errorf("quiet: exit %d\nstdout:\n%s\nstderr:\n%s", code, out, lastStderr)
	}
	// what is left of the banner is the diagnostics, on stderr
	if !strings.Contains(lastStderr, "could not pre-open the shared bastion connection") {
		t.Errorf("quiet: the pre-warm note is not on stderr:\n%s", lastStderr)
	}

	// the shell's exit status reaches docker's exit status
	if code, out := run(Run{Quiet: true}, "exit 7\n"); code != 7 {
		t.Errorf("exit status %d, want 7\n%s", code, out)
	}
	fmt.Println("real image: ok")
}
