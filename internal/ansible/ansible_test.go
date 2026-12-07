package ansible

import (
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
)

func cluster(t *testing.T, js string) autoglue.Cluster {
	t.Helper()
	var c autoglue.Cluster
	if err := json.Unmarshal([]byte(js), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

const goodCluster = `{"bastion_server":{"hostname":"bastion","public_ip_address":"203.0.113.10","ssh_key_id":"k1"},
 "node_pools":[{"servers":[{"role":"master","hostname":"master-1","status":"ready","private_ip_address":"10.0.0.11","ssh_key_id":"k2"}]}]}`

// parsed is the generated inventory, decoded.
type parsed struct {
	All struct {
		Vars     map[string]string `json:"vars"`
		Children map[string]struct {
			Hosts map[string]struct {
				AnsibleHost string `json:"ansible_host"`
			} `json:"hosts"`
			Vars map[string]string `json:"vars"`
		} `json:"children"`
	} `json:"all"`
}

func inventoryOf(t *testing.T, s *Spec) parsed {
	t.Helper()
	var p parsed
	if err := json.Unmarshal([]byte(s.Inventory), &p); err != nil {
		t.Fatalf("inventory is not JSON: %v\n%s", err, s.Inventory)
	}
	return p
}

func build(t *testing.T, js string, o Options) *Spec {
	t.Helper()
	s, err := Build(cluster(t, js), "prod.acme", o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// G1/G2: the two values that reach the ssh config and the shell prompt are checked first.
func TestBuildRefusesAHostileBastionAddressOrClusterName(t *testing.T) {
	for _, bad := range []string{"203.0.113.10; rm -rf /", "1.2.3.4\n", "$(id)", "a b", "x'y"} {
		js := strings.Replace(goodCluster, "203.0.113.10", strings.ReplaceAll(bad, "\n", `\n`), 1)
		if s, err := Build(cluster(t, js), "prod.acme", Options{}); err == nil || !strings.Contains(err.Error(), "contains unexpected characters - refusing") {
			t.Errorf("bastion %q accepted: %v %+v", bad, err, s)
		}
	}
	for _, bad := range []string{"evil'$(id).acme", "a b", "", "x\n", "a;b"} {
		if _, err := Build(cluster(t, goodCluster), bad, Options{}); err == nil || !strings.Contains(err.Error(), "cluster name") {
			t.Errorf("cluster name %q accepted: %v", bad, err)
		}
	}
	for _, js := range []string{`{"node_pools":[]}`, `{"bastion_server":{"hostname":"b"},"node_pools":[]}`, `{"bastion_server":{"public_ip_address":"N/A"}}`} {
		if _, err := Build(cluster(t, js), "prod.acme", Options{}); err == nil {
			t.Errorf("%s: accepted", js)
		}
	}
}

// G4: an injection address is dropped, the real bastion survives a node that calls itself bastion.
func TestInventoryGroupsProxyJumpAndInjection(t *testing.T) {
	s := build(t, `{"bastion_server":{"hostname":"real-bastion","public_ip_address":"203.0.113.10","ssh_key_id":"k1"},"node_pools":[{"servers":[
	  {"role":"master","hostname":"m1","status":"ready","private_ip_address":"10.0.0.11","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"evil","status":"ready","private_ip_address":"{{ lookup(1) }}","ssh_key_id":"k2"},
	  {"role":"bastion","hostname":"fake-bastion","status":"ready","private_ip_address":"10.0.0.99","ssh_key_id":"k2"}]}]}`, Options{})
	p := inventoryOf(t, s)
	if strings.Contains(s.Inventory, "lookup") || strings.Contains(s.Inventory, "evil") {
		t.Fatalf("the injection address got into the inventory:\n%s", s.Inventory)
	}
	if got := strings.Join(s.Groups, ","); got != "bastion_nodes,bastions,masters" {
		t.Fatalf("groups %s", got)
	}
	jump := "-o ProxyJump=cluster@203.0.113.10 -o ControlPath=~/.ssh/cm-%C -o ControlMaster=auto"
	if g := p.All.Children["masters"]; g.Vars["ansible_ssh_common_args"] != jump || g.Hosts["m1"].AnsibleHost != "10.0.0.11" {
		t.Fatalf("masters: %+v", g)
	}
	// the bastion's own connection joins the shared socket (no ProxyJump: it is the jump host)
	b := p.All.Children["bastions"]
	if b.Vars["ansible_ssh_common_args"] != "-o ControlPath=~/.ssh/cm-%C -o ControlMaster=auto" ||
		len(b.Hosts) != 1 || b.Hosts["real-bastion"].AnsibleHost != "203.0.113.10" {
		t.Fatalf("bastions: %+v", b)
	}
	// a node calling itself bastion has a group of its own and cannot hide the real one
	if g := p.All.Children["bastion_nodes"]; g.Hosts["fake-bastion"].AnsibleHost != "10.0.0.99" {
		t.Fatalf("bastion_nodes: %+v", g)
	}
	if p.All.Vars["ansible_user"] != "cluster" {
		t.Fatalf("vars %v", p.All.Vars)
	}
}

// G5: one bad server never takes the inventory down; roles that differ in case are one group.
func TestInventoryOddServersAreDroppedIndividually(t *testing.T) {
	s := build(t, `{"bastion_server":{"hostname":"b","public_ip_address":"203.0.113.10","ssh_key_id":"k1"},"node_pools":[{"servers":[
	  {"role":"master","hostname":"m1","private_ip_address":"10.0.0.11","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"numeric-ip","private_ip_address":12345,"ssh_key_id":"k2"},
	  {"role":"worker","hostname":"w-lower","private_ip_address":"10.0.0.21","ssh_key_id":"k2"},
	  {"role":"Worker","hostname":"w-upper","private_ip_address":"10.0.0.22","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"trailing-nl","private_ip_address":"10.0.0.23\n","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"no-address"},
	  {"role":"worker","hostname":"na","private_ip_address":"N/A"},
	  {"role":null,"hostname":null,"status":"provisioning"},
	  {"role":"worker","hostname":"public-only","public_ip_address":"198.51.100.4"}]}]}`, Options{})
	p := inventoryOf(t, s)
	workers := p.All.Children["workers"].Hosts
	if len(workers) != 3 || workers["w-lower"].AnsibleHost != "10.0.0.21" || workers["w-upper"].AnsibleHost != "10.0.0.22" || workers["public-only"].AnsibleHost != "198.51.100.4" {
		t.Fatalf("workers %+v", workers)
	}
	for _, gone := range []string{"numeric-ip", "trailing-nl", "no-address", `"na"`} {
		if strings.Contains(s.Inventory, gone) {
			t.Errorf("%s is in the inventory", gone)
		}
	}
	if p.All.Children["masters"].Hosts["m1"].AnsibleHost != "10.0.0.11" {
		t.Fatal("the healthy master was lost")
	}
	if len(p.All.Children) != 3 { // bastions, masters, workers
		t.Fatalf("groups %v", s.Groups)
	}
}

func TestIPv6BastionIsBracketedInTheJumpSpecOnly(t *testing.T) {
	s := build(t, strings.Replace(goodCluster, "203.0.113.10", "2001:db8::1", 1), Options{})
	p := inventoryOf(t, s)
	if got := p.All.Children["masters"].Vars["ansible_ssh_common_args"]; !strings.Contains(got, "ProxyJump=cluster@[2001:db8::1] ") {
		t.Fatalf("jump spec %q", got)
	}
	if !strings.HasPrefix(s.SSHConfig, "Host 2001:db8::1\n") || s.PrewarmHost != "2001:db8::1" {
		t.Fatalf("ssh config / prewarm host must use the bare address:\n%s %q", s.SSHConfig, s.PrewarmHost)
	}
}

// G6: the kill switch turns off every user of the shared socket, not just the inventory args.
func TestNoMuxTurnsOffEveryUserOfTheSharedSocket(t *testing.T) {
	s := build(t, goodCluster, Options{NoMux: true})
	for name, text := range map[string]string{"inventory": s.Inventory, "ssh config": s.SSHConfig} {
		if strings.Contains(text, "ControlPath") || strings.Contains(text, "ControlMaster") || strings.Contains(text, "ControlPersist") {
			t.Errorf("%s still multiplexes:\n%s", name, text)
		}
	}
	if s.PrewarmHost != "" {
		t.Fatalf("prewarm host %q", s.PrewarmHost)
	}
	p := inventoryOf(t, s)
	if got := p.All.Children["masters"].Vars["ansible_ssh_common_args"]; got != "-o ProxyJump=cluster@203.0.113.10" {
		t.Fatalf("jump spec %q (no trailing space)", got)
	}
	if got, ok := p.All.Children["bastions"].Vars["ansible_ssh_common_args"]; !ok || got != "" {
		t.Fatalf("bastions vars %v", p.All.Children["bastions"].Vars)
	}
	if !strings.HasPrefix(s.SSHConfig, "Host *\n  User cluster\n") {
		t.Fatalf("ssh config:\n%s", s.SSHConfig)
	}
	// and with it on, all three users of the socket dial the bastion by the same string
	on := build(t, goodCluster, Options{})
	if on.PrewarmHost != "203.0.113.10" || !strings.Contains(on.SSHConfig, "Host 203.0.113.10\n  ControlMaster auto\n  ControlPath ~/.ssh/cm-%C\n  ControlPersist 5m\n") ||
		!strings.Contains(on.Inventory, "ProxyJump=cluster@203.0.113.10 ") {
		t.Fatalf("%+v", on)
	}
}

func TestKeyIDsBastionFirstEachOnce(t *testing.T) {
	s := build(t, `{"bastion_server":{"hostname":"b","public_ip_address":"203.0.113.10","ssh_key_id":"kb"},"node_pools":[{"servers":[
	  {"role":"master","hostname":"m1","private_ip_address":"10.0.0.11","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"w1","private_ip_address":"10.0.0.21","ssh_key_id":"kb"},
	  {"role":"worker","hostname":"w2","private_ip_address":"10.0.0.22","ssh_key_id":"k3"},
	  {"role":"worker","hostname":"w3","private_ip_address":"10.0.0.23","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"w4","private_ip_address":"10.0.0.24"}]}]}`, Options{})
	if got := strings.Join(s.KeyIDs, ","); got != "kb,k2,k3" || !s.BastionKeyFirst {
		t.Fatalf("keys %s first=%v", got, s.BastionKeyFirst)
	}
	if n := strings.Count(s.SSHConfig, "IdentityFile ~/.ssh/gluekube_"); n != 3 ||
		!strings.Contains(s.SSHConfig, "  IdentityFile ~/.ssh/gluekube_0\n  IdentityFile ~/.ssh/gluekube_1\n  IdentityFile ~/.ssh/gluekube_2\n") {
		t.Fatalf("ssh config:\n%s", s.SSHConfig)
	}

	// a bastion without a key: the first key is a node's, and its loss is not fatal by itself
	s = build(t, strings.Replace(goodCluster, `,"ssh_key_id":"k1"`, "", 1), Options{})
	if strings.Join(s.KeyIDs, ",") != "k2" || s.BastionKeyFirst {
		t.Fatalf("keys %v first=%v", s.KeyIDs, s.BastionKeyFirst)
	}
	// no keys at all
	none := `{"bastion_server":{"hostname":"b","public_ip_address":"203.0.113.10"},"node_pools":[{"servers":[{"role":"master","hostname":"m1","private_ip_address":"10.0.0.11"}]}]}`
	if _, err := Build(cluster(t, none), "prod.acme", Options{}); err == nil || !strings.Contains(err.Error(), "no SSH key ids") {
		t.Fatalf("err %v", err)
	}
}

// A key id goes into a URL path in the bootstrap and into a space separated list: refuse odd ones.
func TestKeyIDWithOddCharactersIsRefused(t *testing.T) {
	for _, id := range []string{"a/b", "a b", "a?x=1", "../x", "a\\nb", "k#1"} {
		js := strings.Replace(goodCluster, `"ssh_key_id":"k2"`, `"ssh_key_id":"`+id+`"`, 1)
		if _, err := Build(cluster(t, js), "prod.acme", Options{}); err == nil || !strings.Contains(err.Error(), "ssh key id") {
			t.Errorf("%q accepted: %v", id, err)
		}
	}
}

func TestAnsibleCfg(t *testing.T) {
	s := build(t, goodCluster, Options{})
	if s.AnsibleCfg != "[defaults]\ninventory = /home/ansible/inventory.yml\nhost_key_checking = False\ngathering = explicit\ninterpreter_python = auto_silent\nforks = 8\n\n[ssh_connection]\nretries = 3\n" {
		t.Fatalf("%q", s.AnsibleCfg)
	}
	for _, line := range []string{"User cluster", "StrictHostKeyChecking no", "UserKnownHostsFile /dev/null", "LogLevel ERROR"} {
		if !strings.Contains(s.SSHConfig, "  "+line+"\n") {
			t.Errorf("ssh config lacks %q:\n%s", line, s.SSHConfig)
		}
	}
}

func envArgs(args []string) map[string]string {
	m := map[string]string{}
	for i, a := range args {
		if a == "-e" {
			// a name-only -e (the API key) has no value in the argv: docker reads it from its environment
			if k, v, ok := strings.Cut(args[i+1], "="); ok {
				m[k] = v
			}
		}
	}
	return m
}

func TestDockerArgs(t *testing.T) {
	s := build(t, goodCluster, Options{})
	args, err := s.DockerArgs(Run{Endpoint: "https://autoglue.example/api/v1", OrgID: "org-1"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, "\n")
	for _, want := range []string{"run\n-i\n--rm\n--init\n--hostname\ngluekube-ansible\n--tmpfs\n/home/ansible/.ssh:rw,mode=0700,uid=1000,gid=1000\n-w\n/home/ansible\n"} {
		if !strings.HasPrefix(joined, want) {
			t.Fatalf("argv starts:\n%s", joined[:200])
		}
	}
	for _, no := range []string{"\n-t\n", "-v\n"} {
		if strings.Contains(joined, no) {
			t.Errorf("unexpected %q without a terminal or a mount", no)
		}
	}
	if tail := args[len(args)-4:]; tail[0] != Image || tail[1] != "python3" || tail[2] != "-c" || tail[3] != `import os; exec(os.environ["GLUEKUBE_BOOTSTRAP_PY"])` {
		t.Fatalf("tail %v", tail)
	}
	env := envArgs(args)
	if env["AUTOGLUE_ENDPOINT"] != "https://autoglue.example/api/v1" || env["AUTOGLUE_ORG_ID"] != "org-1" || env["GLUEKUBE_CLUSTER_NAME"] != "prod.acme" ||
		env["GLUEKUBE_SSH_KEY_IDS"] != "k1 k2" || env["GLUEKUBE_BASTION_KEY_FIRST"] != "1" || env["GLUEKUBE_BASTION_HOST"] != "203.0.113.10" ||
		env["GLUEKUBE_WORK_MOUNTED"] != "0" || env["GLUEKUBE_INVENTORY_YML"] != s.Inventory || env["GLUEKUBE_SSH_CONFIG"] != s.SSHConfig ||
		env["GLUEKUBE_ANSIBLE_CFG"] != s.AnsibleCfg || env["GLUEKUBE_BOOTSTRAP_PY"] != Bootstrap {
		t.Fatalf("env %v", env)
	}
	if _, ok := env["GLUEKUBE_BANNER"]; ok {
		t.Fatal("banner switched off without a command")
	}

	// terminal, mount, command
	args, err = s.DockerArgs(Run{Endpoint: "e", OrgID: "o", TTY: true, WorkDir: "/workspaces/proj", Quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(args, "\n")
	if !strings.HasPrefix(joined, "run\n-i\n-t\n--rm\n--init\n") || !strings.Contains(joined, "\n-v\n/workspaces/proj:/work\n-w\n/work\n") {
		t.Fatalf("argv:\n%s", joined[:300])
	}
	if e := envArgs(args); e["GLUEKUBE_WORK_MOUNTED"] != "1" || e["GLUEKUBE_BANNER"] != "none" {
		t.Fatalf("env %v", e)
	}
}

// The API key is named, never given: docker reads its value from its own environment, so it is not
// in the docker client's command line (ps, /proc/<pid>/cmdline).
func TestAPIKeyIsNotInTheArgv(t *testing.T) {
	s := build(t, goodCluster, Options{})
	args, err := s.DockerArgs(Run{Endpoint: "e", OrgID: "o"})
	if err != nil {
		t.Fatal(err)
	}
	const key = "sekret-api-key-0123"
	for i, a := range args {
		if strings.Contains(a, key) || strings.HasPrefix(a, "AUTOGLUE_API_KEY=") {
			t.Fatalf("argv[%d] has the key: %q", i, a)
		}
	}
	named := false
	for i, a := range args {
		if a == "AUTOGLUE_API_KEY" && args[i-1] == "-e" {
			named = true
		}
	}
	if !named {
		t.Fatal("the API key is not passed through by name")
	}
	env := DockerEnv([]string{"PATH=/bin", "AUTOGLUE_API_KEY=stale"}, key)
	if strings.Join(env, "|") != "PATH=/bin|AUTOGLUE_API_KEY="+key {
		t.Fatalf("%v", env)
	}
}

func TestDockerArgsRefuseAnOversizedValue(t *testing.T) {
	s := build(t, goodCluster, Options{})
	s.Inventory = strings.Repeat("x", maxEnvValue+1)
	if _, err := s.DockerArgs(Run{}); err == nil || !strings.Contains(err.Error(), "GLUEKUBE_INVENTORY_YML") {
		t.Fatalf("err %v", err)
	}
}

func TestCanMount(t *testing.T) {
	for dir, want := range map[string]bool{
		"/workspaces/glueops": true, "/workspaces/a/b c": true, "/workspaces": false, "/workspaces/": false, "/home/vscode": false,
		"/workspacesx/a": false, "/workspaces/a:ro": false, "/workspaces/a,b": false, "": false, "/workspaces/a\nb": false,
	} {
		if got := CanMount(dir); got != want {
			t.Errorf("CanMount(%q) = %v, want %v", dir, got, want)
		}
		if got := WorkDir(dir); (got != "") != want {
			t.Errorf("WorkDir(%q) = %q", dir, got)
		}
	}
}

// developer-setup.sh in GlueOps/codespaces pre-pulls what `ansible image` prints: it must stay one
// digest-pinned reference.
func TestImageIsPinnedByDigest(t *testing.T) {
	if !regexp.MustCompile(`^[a-z0-9./-]+:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`).MatchString(Image) {
		t.Fatalf("image %q", Image)
	}
}

func TestEmbeddedBootstrapIsPython(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	cmd := exec.Command(py, "-c", "import ast,sys; ast.parse(sys.stdin.read())")
	cmd.Stdin = strings.NewReader(Bootstrap)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
