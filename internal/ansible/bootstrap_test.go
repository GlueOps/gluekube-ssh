package ansible

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// The bootstrap runs inside the container; here it runs on this machine, in a temporary home, with
// the environment `docker run` would give it (taken from DockerArgs, so the two cannot drift) and a
// mock AutoGlue API. What needs the real image (ansible itself, the tmpfs) is the docker test.

type mockAPI struct {
	mu   sync.Mutex
	reqs []string
	fail map[string]bool
	srv  *httptest.Server
	// redirectTo, when set, answers every request with a 302 to that server
	redirectTo string
}

func newMockAPI(t *testing.T, fail ...string) *mockAPI {
	return newMockAPIAt(t, "127.0.0.1:0", fail...)
}

// newMockAPIAt serves on addr: the real-image test needs one a container can reach (0.0.0.0).
func newMockAPIAt(t *testing.T, addr string, fail ...string) *mockAPI {
	m := &mockAPI{fail: map[string]bool{}}
	for _, f := range fail {
		m.fail[f] = true
	}
	re := regexp.MustCompile(`^/ssh/([\w-]+)$`)
	m.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		sub := re.FindStringSubmatch(r.URL.Path)
		if m.redirectTo != "" {
			http.Redirect(w, r, m.redirectTo+r.URL.RequestURI(), http.StatusFound)
			return
		}
		m.reqs = append(m.reqs, fmt.Sprintf("%s?%s key=%s org=%s", r.URL.Path, r.URL.RawQuery, r.Header.Get("X-API-KEY"), r.Header.Get("X-Org-ID")))
		if sub == nil || r.URL.Query().Get("reveal") != "true" {
			http.NotFound(w, r)
			return
		}
		if m.fail[sub[1]] {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"private_key":"-----BEGIN FAKE %s-----"}`, sub[1])
	}))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = m.srv.Listener.Close()
	m.srv.Listener = ln
	m.srv.Start()
	t.Cleanup(m.srv.Close)
	return m
}

type result struct {
	code           int
	stdout, stderr string
	home           string
}

// runBootstrap runs the bootstrap for the cluster with stdin as the shell's input.
func runBootstrap(t *testing.T, js string, o Options, r Run, api *mockAPI, stdin string, extraEnv ...string) result {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	s := build(t, js, o)
	r.Endpoint = api.srv.URL
	r.OrgID = "org-123"
	args, err := s.DockerArgs(r)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "AUTOGLUE_API_KEY=test-api-key",
		"GLUEKUBE_BASTION_HOST=" /* no real ssh in a unit test: the pre-warm is the docker test's */}
	for k, v := range envArgs(args) {
		if k != "GLUEKUBE_BASTION_HOST" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, extraEnv...)
	cmd := exec.Command(py, "-c", `import os; exec(os.environ["GLUEKUBE_BOOTSTRAP_PY"])`)
	cmd.Env, cmd.Stdin = env, strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return result{code: code, stdout: out.String(), stderr: errb.String(), home: home}
}

const shellCluster = `{"bastion_server":{"hostname":"bastion","public_ip_address":"203.0.113.10","ssh_key_id":"key-bastion"},"node_pools":[{"servers":[
 {"role":"master","hostname":"master-1","status":"ready","private_ip_address":"10.0.0.11","ssh_key_id":"key-nodes"},
 {"role":"worker","hostname":"worker-1","status":"ready","private_ip_address":"10.0.0.21","ssh_key_id":"key-nodes"},
 {"role":null,"hostname":null,"status":"provisioning"}]}]}`

func has(t *testing.T, what, text, want string) {
	t.Helper()
	if !strings.Contains(text, want) {
		t.Errorf("%s: %q not in:\n%s", what, want, text)
	}
}

func lacks(t *testing.T, what, text, bad string) {
	t.Helper()
	if strings.Contains(text, bad) {
		t.Errorf("%s: %q is in:\n%s", what, bad, text)
	}
}

func TestBootstrapLaysDownTheShell(t *testing.T) {
	api := newMockAPI(t)
	res := runBootstrap(t, shellCluster, Options{}, Run{WorkDir: "/workspaces/x"}, api, `cat ~/.ssh/config
stat -c '%a %n' ~/.ssh/gluekube_*
cat ~/.ssh/gluekube_0
cat ~/.ssh/gluekube_1
cat ~/inventory.yml
cat ~/.ansible.cfg
env | grep -q '^AUTOGLUE_API_KEY=' || echo "api key scrubbed"
env | grep -q 'GLUEKUBE_BOOTSTRAP_PY' || echo "bootstrap scrubbed"
env | grep -q 'GLUEKUBE_INVENTORY_YML' || echo "inventory scrubbed"
echo "ansible_config=$ANSIBLE_CONFIG"
bash -ic 'echo "PS1=$PS1"; for h in raw inv pycheck gkhelp; do echo "helper:$h=$(type -t "$h")"; done' 2>/dev/null
bash -ic 'gkhelp' 2>/dev/null | grep -c "Explore (read-only):" | sed 's/^/gkhelp-sections=/'
`)
	if res.code != 0 {
		t.Fatalf("exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	out := res.stdout
	// the banner, with the groups and what is real on this cluster
	has(t, "banner", out, "GlueKube Ansible shell - prod.acme")
	has(t, "groups", out, "Groups: bastions(1)  masters(1)  workers(1)")
	has(t, "example uses a real group", out, "ansible workers --list-hosts")
	has(t, "inventory example", out, "ansible-inventory --graph")
	has(t, "python note is conditional", out, "has no python3 - use raw or")
	has(t, "/work", out, "/work is your current directory, mounted read-write.")
	lacks(t, "no blanket python claim", out, "Nodes have no python3")
	lacks(t, "shortcuts hidden when piped", out, "Shortcuts:") // ~/.bashrc is not read by a piped shell
	lacks(t, "no key warnings", out, "WARNING")
	// ssh config and keys
	has(t, "ssh config", out, "Host *\n  User cluster\n  StrictHostKeyChecking no")
	has(t, "multiplexed bastion hop", out, "ControlMaster auto")
	has(t, "key mode", out, "600 "+res.home+"/.ssh/gluekube_0")
	has(t, "key content from the API", out, "BEGIN FAKE key-bastion")
	has(t, "bastion key is first", out, "-----BEGIN FAKE key-bastion-----\n-----BEGIN FAKE key-nodes-----")
	for _, f := range []string{".ssh/gluekube_0", ".ssh/gluekube_1", ".ssh/config"} {
		if st, err := os.Stat(filepath.Join(res.home, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, st, err)
		}
	}
	if st, _ := os.Stat(filepath.Join(res.home, ".ssh")); st.Mode().Perm() != 0o700 {
		t.Errorf(".ssh mode %v", st.Mode().Perm())
	}
	// inventory and ansible config on disk are what Build made
	s := build(t, shellCluster, Options{})
	if b, _ := os.ReadFile(filepath.Join(res.home, "inventory.yml")); string(b) != s.Inventory {
		t.Errorf("inventory.yml differs:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(res.home, ".ansible.cfg")); string(b) != s.AnsibleCfg {
		t.Errorf(".ansible.cfg differs:\n%s", b)
	}
	// secrets and the bootstrap itself are gone from the shell's environment
	for _, want := range []string{"api key scrubbed", "bootstrap scrubbed", "inventory scrubbed", "ansible_config=" + res.home + "/.ansible.cfg"} {
		has(t, "environment", out, want)
	}
	// prompt and helpers
	has(t, "PS1", out, "PS1=")
	has(t, "PS1 carries the cluster", out, "prod.acme")
	for _, want := range []string{"helper:raw=function", "helper:inv=alias", "helper:pycheck=function", "helper:gkhelp=function", "gkhelp-sections=1"} {
		has(t, "helpers", out, want)
	}
	// the API saw the key and org of the run, once per key id, with reveal
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.reqs) != 2 {
		t.Fatalf("requests: %v", api.reqs)
	}
	has(t, "request", strings.Join(api.reqs, "\n"), "/ssh/key-bastion?reveal=true key=test-api-key org=org-123")
	has(t, "request", strings.Join(api.reqs, "\n"), "/ssh/key-nodes?reveal=true key=test-api-key org=org-123")
}

// With a command given (-- on the command line) stdout is only that command's output; what the
// banner would have said that matters goes to stderr.
func TestBootstrapQuietKeepsStdoutForTheCommand(t *testing.T) {
	api := newMockAPI(t, "key-nodes")
	res := runBootstrap(t, shellCluster, Options{}, Run{Quiet: true}, api, "echo hello\necho there\n")
	if res.code != 0 || res.stdout != "hello\nthere\n" {
		t.Fatalf("exit %d stdout %q stderr %q", res.code, res.stdout, res.stderr)
	}
	lacks(t, "no banner on stderr either", res.stderr, "GlueKube Ansible shell")
	lacks(t, "no groups line", res.stderr, "Groups:")
	has(t, "a key warning is kept, on stderr", res.stderr, "WARNING: could not fetch SSH key(s): key-nodes")
	// ... and gkhelp still has the banner to reprint
	if b, err := os.ReadFile(filepath.Join(res.home, ".gluekube-banner")); err != nil || !strings.Contains(string(b), "Explore (read-only):") {
		t.Fatalf("banner file: %v %q", err, b)
	}
}

func TestBootstrapKeyFailures(t *testing.T) {
	// the bastion's key is the one every hop needs: failing to fetch it is fatal, and no shell starts
	api := newMockAPI(t, "key-bastion")
	res := runBootstrap(t, shellCluster, Options{}, Run{}, api, "echo SHELL-STARTED\n")
	if res.code != 1 || strings.Contains(res.stdout, "SHELL-STARTED") {
		t.Fatalf("bastion key: exit %d\n%s", res.code, res.stdout)
	}
	has(t, "bastion key", res.stdout, "ERROR: could not fetch the BASTION SSH key (key-bastion")
	has(t, "bastion key", res.stdout, "Not starting a broken shell.")

	// every key failing is fatal too
	api = newMockAPI(t, "key-bastion", "key-nodes")
	if res := runBootstrap(t, shellCluster, Options{}, Run{}, api, "echo SHELL-STARTED\n"); res.code != 1 || strings.Contains(res.stdout, "SHELL-STARTED") {
		t.Fatalf("all keys: exit %d\n%s", res.code, res.stdout)
	}

	// a node key alone is a warning: the shell starts
	api = newMockAPI(t, "key-nodes")
	res = runBootstrap(t, shellCluster, Options{}, Run{}, api, "echo SHELL-STARTED\n")
	if res.code != 0 || !strings.Contains(res.stdout, "SHELL-STARTED") {
		t.Fatalf("node key: exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	has(t, "node key", res.stdout, "WARNING: could not fetch SSH key(s): key-nodes")

	// a bastion with no key of its own: key 0 is then a node's, and losing it is a warning, not fatal
	// (BASTION_KEY_FIRST is 0), as long as some key was fetched
	noBastionKey := `{"bastion_server":{"hostname":"bastion","public_ip_address":"203.0.113.10"},"node_pools":[{"servers":[
	  {"role":"master","hostname":"m1","private_ip_address":"10.0.0.11","ssh_key_id":"key-a"},
	  {"role":"worker","hostname":"w1","private_ip_address":"10.0.0.21","ssh_key_id":"key-b"}]}]}`
	api = newMockAPI(t, "key-a")
	res = runBootstrap(t, noBastionKey, Options{}, Run{}, api, "echo SHELL-STARTED\n")
	if res.code != 0 || !strings.Contains(res.stdout, "SHELL-STARTED") {
		t.Fatalf("no bastion key: exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	has(t, "no bastion key", res.stdout, "WARNING: could not fetch SSH key(s): key-a")
}

// The shell's last status is the container's exit status: a piped command's failure is seen.
func TestBootstrapExitStatusIsTheShells(t *testing.T) {
	for stdin, want := range map[string]int{"exit 7\n": 7, "true\n": 0, "false\n": 1, "echo ok\nexit 3\n": 3} {
		if res := runBootstrap(t, shellCluster, Options{}, Run{Quiet: true}, newMockAPI(t), stdin); res.code != want {
			t.Errorf("%q: exit %d, want %d (%s%s)", stdin, res.code, want, res.stdout, res.stderr)
		}
	}
}

// No SIGPIPE noise: python's ignored SIGPIPE must not leak into the shell's pipelines.
func TestBootstrapRestoresSIGPIPE(t *testing.T) {
	res := runBootstrap(t, shellCluster, Options{}, Run{Quiet: true}, newMockAPI(t), "yes | head -n 1\necho done\n")
	if res.code != 0 || res.stdout != "y\ndone\n" || strings.Contains(res.stderr, "Broken pipe") {
		t.Fatalf("exit %d %q %q", res.code, res.stdout, res.stderr)
	}
}

func TestNoBannerSwitchedOffByDefault(t *testing.T) {
	res := runBootstrap(t, shellCluster, Options{NoMux: true}, Run{}, newMockAPI(t), "true\n")
	if res.code != 0 || !strings.Contains(res.stdout, "Type exit to leave.") || res.stderr != "" {
		t.Fatalf("exit %d %q %q", res.code, res.stdout, res.stderr)
	}
}

// The API key is a custom header and urllib re-sends custom headers to wherever a 30x points. The
// Go client never follows a redirect; neither may the bootstrap (it was inherited from the bash script).
func TestBootstrapDoesNotFollowRedirectsWithTheAPIKey(t *testing.T) {
	elsewhere := newMockAPI(t)
	api := newMockAPI(t)
	api.redirectTo = elsewhere.srv.URL
	res := runBootstrap(t, shellCluster, Options{}, Run{}, api, "echo SHELL-STARTED\n")
	elsewhere.mu.Lock()
	got := append([]string(nil), elsewhere.reqs...)
	elsewhere.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the key was sent to the redirect target: %v", got)
	}
	if res.code == 0 || strings.Contains(res.stdout, "SHELL-STARTED") {
		t.Fatalf("keys came from a redirect: exit %d\n%s", res.code, res.stdout)
	}
}
