// Package ansible builds the Ansible shell: a container of a pinned Ansible image that has the
// cluster's inventory, SSH config and keys, and drops into bash. The container's own bootstrap
// (bootstrap.py, embedded) fetches the keys from AutoGlue with the API key it is given, so the
// private keys never pass through the docker command line or `docker inspect`.
package ansible

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
)

// Image is the Ansible image, pinned by digest. `gluekube-ssh ansible image` prints it: the VM
// golden image build reads it from there to pre-pull it (developer-setup.sh in GlueOps/codespaces).
// Nothing bumps it automatically: change it by hand, and check the shell still boots (the docker
// test: GLUEKUBE_TEST_DOCKER=1 go test ./internal/ansible -run RealImage).
const Image = "willhallonline/ansible:2.19-debian-trixie-slim@sha256:51e9769e83a1b7afcf6ddd2a232a4f766b98c91a31e8476aee4e57677e106e3c"

// Bootstrap is the program that runs inside the container (python3, delivered in an environment
// variable, never a mount). It is the bash script's bootstrap.py, plus GLUEKUBE_BANNER=none.
//
//go:embed bootstrap.py
var Bootstrap string

// controlPath is the shared SSH control socket, inside the container (ssh expands the ~ there).
//
// CONTRACT: %C hashes (local host, remote host, port, remote user), so the three users of this
// socket must dial the bastion by the SAME string - the ProxyJump spec, the `Host` block of the ssh
// config, and the bootstrap's pre-warm (PrewarmHost). Change one to a hostname while another uses
// the IP and sharing silently reverts to one connection per fork, with no error.
const (
	controlPath    = "~/.ssh/cm-%C"
	controlPersist = "5m"
	muxArgs        = "-o ControlPath=" + controlPath + " -o ControlMaster=auto"
)

var (
	// \z, not $: a trailing newline must not slip past. Used for every address that ends up
	// in the inventory, where ansible_host is a Jinja2-templated sink ("{{ lookup(...) }}").
	addrRE        = regexp.MustCompile(`^[A-Za-z0-9.:_-]+\z`)
	clusterNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+\z`)
	// key ids end up in a URL path in the bootstrap and in a space separated list
	keyIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]+\z`)
)

// Options change how the shell is built.
type Options struct {
	// NoMux turns SSH multiplexing off everywhere: each fork dials the bastion separately. It is
	// the escape hatch if a poisoned control socket makes every fork fail "UNREACHABLE".
	NoMux bool
}

// Spec is everything the container needs, except the API key and the cluster's endpoint.
type Spec struct {
	ClusterName     string
	Inventory       string   // JSON (which is YAML) for ansible
	SSHConfig       string   // ~/.ssh/config in the container
	AnsibleCfg      string   // ~/.ansible.cfg
	KeyIDs          []string // SSH keys the bootstrap fetches: the bastion's first, no duplicates
	BastionKeyFirst bool     // KeyIDs[0] is the bastion's: failing to fetch it is fatal
	PrewarmHost     string   // the bastion address to pre-open a shared connection to; "" with NoMux
	Groups          []string // the inventory's groups, sorted
}

type host struct {
	AnsibleHost string `json:"ansible_host"`
}

type group struct {
	Hosts map[string]host   `json:"hosts"`
	Vars  map[string]string `json:"vars"`
}

type inventory struct {
	All struct {
		Vars     map[string]string `json:"vars"`
		Children map[string]group  `json:"children"`
	} `json:"all"`
}

// Build checks a cluster and makes the Ansible shell's inventory, SSH config and key list.
//
// The bastion address and the cluster name are checked because they reach the generated ssh config
// and the shell prompt. A node whose usable address is missing or malformed is dropped from the
// inventory (not the whole shell), since ansible_host would otherwise execute an API-supplied
// template on the controller. The synthetic bastions group is added last, so a node whose own role
// is "bastion" can never overwrite the real bastion.
func Build(c autoglue.Cluster, clusterName string, o Options) (*Spec, error) {
	b := c.Bastion
	if b == nil || b.PublicIP == "" {
		return nil, errors.New("the cluster has no bastion - cannot run the Ansible shell")
	}
	if !addrRE.MatchString(b.PublicIP) {
		return nil, fmt.Errorf("bastion address %q contains unexpected characters - refusing", b.PublicIP)
	}
	if !clusterNameRE.MatchString(clusterName) {
		return nil, fmt.Errorf("cluster name %q contains unexpected characters - refusing", clusterName)
	}

	// An IPv6 literal must be bracketed in a ProxyJump spec or ssh rejects it.
	jumpHost := b.PublicIP
	if strings.Contains(jumpHost, ":") {
		jumpHost = "[" + jumpHost + "]"
	}
	mux := muxArgs
	prewarm := b.PublicIP
	if o.NoMux {
		mux, prewarm = "", ""
	}
	proxyArgs := strings.TrimSpace("-o ProxyJump=cluster@" + jumpHost + " " + mux)

	var inv inventory
	inv.All.Vars = map[string]string{"ansible_user": "cluster"}
	inv.All.Children = map[string]group{}
	for _, n := range c.Nodes() {
		if n.Hostname == "" || n.Role == "" {
			continue // still being provisioned
		}
		ip := n.Address()
		if !addrRE.MatchString(ip) {
			continue
		}
		// group on the lower-cased role: "worker" and "Worker" are one group, not two that
		// then collide. A node whose own role is "bastion" gets a name of its own.
		name := strings.ToLower(n.Role) + "s"
		if strings.ToLower(n.Role) == "bastion" {
			name = "bastion_nodes"
		}
		g, ok := inv.All.Children[name]
		if !ok {
			g = group{Hosts: map[string]host{}, Vars: map[string]string{"ansible_ssh_common_args": proxyArgs}}
		}
		g.Hosts[n.Hostname] = host{AnsibleHost: ip}
		inv.All.Children[name] = g
	}
	// The bastion's OWN connection joins the same shared socket: left alone, ansible generates its
	// own ControlPath and the bastion becomes the one host that opens a new TCP session per run,
	// which a bastion that rate-limits SSH per source refuses. ControlPersist is deliberately not
	// set here: ansible's own ssh_args carry one ahead of these and ssh takes the first.
	bastionName := b.Hostname
	if bastionName == "" {
		bastionName = "bastion"
	}
	inv.All.Children["bastions"] = group{
		Hosts: map[string]host{bastionName: {AnsibleHost: b.PublicIP}},
		Vars:  map[string]string{"ansible_ssh_common_args": mux},
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(inv); err != nil {
		return nil, fmt.Errorf("build the inventory: %w", err)
	}
	groups := make([]string, 0, len(inv.All.Children))
	for g := range inv.All.Children {
		groups = append(groups, g)
	}
	sort.Strings(groups)

	// Every SSH key of the cluster, the bastion's first and each once. Each becomes an IdentityFile
	// under Host *, and sshd's default MaxAuthTries (6) disconnects a host once too many keys were
	// offered before the right one: the bastion's key first means the ProxyJump hop, whose failure
	// makes every node UNREACHABLE, is never the connection that exhausts the limit.
	var keyIDs []string
	seen := map[string]bool{}
	add := func(id string) error {
		if id == "" || seen[id] {
			return nil
		}
		if !keyIDRE.MatchString(id) {
			return fmt.Errorf("ssh key id %q contains unexpected characters - refusing", id)
		}
		seen[id] = true
		keyIDs = append(keyIDs, id)
		return nil
	}
	if err := add(b.SSHKeyID); err != nil {
		return nil, err
	}
	for _, n := range c.Nodes() {
		if err := add(n.SSHKeyID); err != nil {
			return nil, err
		}
	}
	if len(keyIDs) == 0 {
		return nil, errors.New("no SSH key ids found for this cluster")
	}

	// SSH client config for both hops. Every hop to the bastion shares ONE multiplexed connection
	// through the control socket (bootstrap.py pre-warms it), or each fork dials the bastion
	// separately, which trips sshd's MaxStartups and any per-source connection rate limit.
	var cfg strings.Builder
	if !o.NoMux {
		fmt.Fprintf(&cfg, "Host %s\n  ControlMaster auto\n  ControlPath %s\n  ControlPersist %s\n\n", b.PublicIP, controlPath, controlPersist)
	}
	cfg.WriteString("Host *\n  User cluster\n  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n  LogLevel ERROR\n")
	for i := range keyIDs {
		fmt.Fprintf(&cfg, "  IdentityFile ~/.ssh/gluekube_%d\n", i)
	}

	return &Spec{
		ClusterName: clusterName,
		Inventory:   strings.TrimSuffix(buf.String(), "\n"),
		SSHConfig:   cfg.String(),
		// With the control socket pre-warmed the forks multiplex over one connection, so forks
		// is a parallelism choice, not a connection budget; retries absorb a transient drop.
		AnsibleCfg: "[defaults]\ninventory = /home/ansible/inventory.yml\nhost_key_checking = False\ngathering = explicit\n" +
			"interpreter_python = auto_silent\nforks = 8\n\n[ssh_connection]\nretries = 3\n",
		KeyIDs:          keyIDs,
		BastionKeyFirst: b.SSHKeyID != "",
		PrewarmHost:     prewarm,
		Groups:          groups,
	}, nil
}

// Run is how one container is started.
type Run struct {
	Endpoint string // AutoGlue API endpoint (the container fetches the SSH keys from it)
	OrgID    string
	TTY      bool   // stdin is a terminal
	WorkDir  string // host directory to mount at /work; "" mounts nothing
	Quiet    bool   // a command was given: no banner on stdout
}

// CanMount reports whether dir can be bind-mounted at /work. The host docker daemon of a CDE only
// shares /workspaces, and a ':' or ',' would be misread in the mount spec.
func CanMount(dir string) bool {
	return len(dir) > len("/workspaces/") && strings.HasPrefix(dir, "/workspaces/") && !strings.ContainsAny(dir, ":,\n")
}

// maxEnvValue keeps each -e value well under the kernel's limit on one argument (128 KiB).
const maxEnvValue = 100 << 10

// DockerArgs is the argv of `docker run` for the shell. The API key is not in it: it is named
// only (-e AUTOGLUE_API_KEY), docker reads its value from DockerEnv, so it is not in the docker
// client's ps-visible command line. It is in the container's environment, as before, until the
// bootstrap scrubs it.
func (s *Spec) DockerArgs(r Run) ([]string, error) {
	args := []string{"run", "-i"}
	if r.TTY {
		args = append(args, "-t")
	}
	// --init: without it bash is PID 1 in the container and ignores SIGINT/SIGTERM, so a Ctrl-C
	// kills the docker client after its grace period but leaves the command running on the cluster.
	args = append(args, "--rm", "--init", "--hostname", "gluekube-ansible",
		"--tmpfs", "/home/ansible/.ssh:rw,mode=0700,uid=1000,gid=1000")
	workdir, mounted := "/home/ansible", "0"
	if r.WorkDir != "" {
		args = append(args, "-v", r.WorkDir+":/work")
		workdir, mounted = "/work", "1"
	}
	args = append(args, "-w", workdir)

	bastionFirst := "0"
	if s.BastionKeyFirst {
		bastionFirst = "1"
	}
	env := []struct{ k, v string }{
		{"AUTOGLUE_ENDPOINT", r.Endpoint},
		{"AUTOGLUE_ORG_ID", r.OrgID},
		{"GLUEKUBE_CLUSTER_NAME", s.ClusterName},
		{"GLUEKUBE_SSH_KEY_IDS", strings.Join(s.KeyIDs, " ")},
		{"GLUEKUBE_BASTION_KEY_FIRST", bastionFirst},
		{"GLUEKUBE_BASTION_HOST", s.PrewarmHost},
		{"GLUEKUBE_INVENTORY_YML", s.Inventory},
		{"GLUEKUBE_SSH_CONFIG", s.SSHConfig},
		{"GLUEKUBE_ANSIBLE_CFG", s.AnsibleCfg},
		{"GLUEKUBE_WORK_MOUNTED", mounted},
		{"GLUEKUBE_BOOTSTRAP_PY", Bootstrap},
	}
	if r.Quiet {
		env = append(env, struct{ k, v string }{"GLUEKUBE_BANNER", "none"})
	}
	args = append(args, "-e", "AUTOGLUE_API_KEY")
	for _, e := range env {
		if len(e.v) > maxEnvValue {
			return nil, fmt.Errorf("%s is %d bytes: too large to pass to the container", e.k, len(e.v))
		}
		args = append(args, "-e", e.k+"="+e.v)
	}
	return append(args, Image, "python3", "-c", `import os; exec(os.environ["GLUEKUBE_BOOTSTRAP_PY"])`), nil
}

// DockerEnv is the environment of the docker client: base, with the API key under the name
// DockerArgs passes through.
func DockerEnv(base []string, apiKey string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, "AUTOGLUE_API_KEY=") {
			out = append(out, kv)
		}
	}
	return append(out, "AUTOGLUE_API_KEY="+apiKey)
}

// WorkDir is dir if it can be mounted, "" if not.
func WorkDir(dir string) string {
	if CanMount(dir) {
		return dir
	}
	return ""
}
