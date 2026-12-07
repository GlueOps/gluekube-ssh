// Package sshx builds the ssh command lines gluekube-ssh runs, keeps the cluster's SSH keys in a
// private in-process agent, and runs ssh.
//
// Every hop authenticates from that agent and nothing is forwarded: GlueOps bastions run with
// `AllowAgentForwarding no`, so `ssh -A bastion "ssh node"` fails with "Permission denied
// (publickey)". A node is reached with a ProxyCommand that only proxies stdio through the
// bastion, which needs AllowTcpForwarding alone.
package sshx

import (
	"fmt"
	"regexp"
	"strings"
)

// User is the account on the bastion and on every node.
const User = "cluster"

// baseOpts are the options of every ssh invocation. The keepalives matter most for a port
// forward that is left running: without them a silently dropped TCP connection leaves a tunnel
// that looks alive while kubectl hangs against it. 15s x 3 tears it down in about 45s.
// Host-key checking is off on purpose (throwaway cluster hosts), as in the bash script.
var baseOpts = []string{
	"-o", "StrictHostKeyChecking=no",
	"-o", "UserKnownHostsFile=/dev/null",
	"-o", "LogLevel=ERROR",
	"-o", "ServerAliveInterval=15",
	"-o", "ServerAliveCountMax=3",
	// The user's ~/.ssh/config applies to these connections too, and several of its usual
	// settings break them: IdentitiesOnly=yes hides the private agent's keys, a ControlMaster
	// leaves a forward alive behind our back, ForwardAgent=yes would hand the bastion and node
	// keys to the node. Say what we need; the ProxyCommand repeats these for the bastion hop.
	"-o", "IdentitiesOnly=no",
	"-o", "ControlMaster=no",
	"-o", "ControlPath=none",
	"-o", "ForwardAgent=no",
}

// BatchOpts make ssh fail instead of asking for a password or passphrase: use them whenever
// nothing is typed at the connection (a remote command, a forward, a kubeconfig fetch).
var BatchOpts = []string{"-o", "BatchMode=yes"}

var (
	addrRE = regexp.MustCompile(`^[A-Za-z0-9.:_-]+$`)
	// the agent socket path goes into a ProxyCommand string that a shell runs
	sockRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
)

// CheckAddr refuses an address that is missing or could do harm in a shell. Both addresses come
// from the API; the bastion's goes into the ProxyCommand string and the node's is substituted for
// %h inside it, so a hostile value would reach a shell. Do not rely on ssh's own hostname checks.
func CheckAddr(addr string) error {
	if addr == "" || addr == "N/A" {
		return fmt.Errorf("this server has no usable address")
	}
	if !addrRE.MatchString(addr) {
		return fmt.Errorf("address %q contains unexpected characters - refusing", addr)
	}
	return nil
}

// Target is where an ssh command goes.
type Target struct {
	// Agent is the key agent's socket. It is passed as IdentityAgent, which wins over a
	// user's ssh_config (a password manager's agent, say), and to the bastion hop too.
	Agent   string
	Bastion string // the bastion's address
	// Node is the node's address, reached through the bastion. "" means the bastion itself,
	// a single direct hop.
	Node string
}

// Args is the argv of `ssh` for t. opts are ssh options (before the destination); remote is the
// command to run there (after it), empty for a login shell or -N.
//
// The node hop is a ProxyCommand and not -o ProxyJump=: a ProxyJump child does not inherit the
// parent's command-line -o options, so the bastion hop would run with default host-key checking
// and fail against these hosts. The ProxyCommand states the same options explicitly.
func Args(t Target, opts, remote []string) ([]string, error) {
	if err := CheckAddr(t.Bastion); err != nil {
		return nil, fmt.Errorf("bastion: %w", err)
	}
	common := append([]string(nil), baseOpts...)
	if t.Agent != "" {
		if !sockRE.MatchString(t.Agent) {
			return nil, fmt.Errorf("agent socket path %q contains unexpected characters", t.Agent)
		}
		common = append(common, "-o", "IdentityAgent="+t.Agent)
	}
	args := append([]string(nil), common...)
	dest := User + "@" + t.Bastion
	if t.Node != "" {
		if err := CheckAddr(t.Node); err != nil {
			return nil, fmt.Errorf("node: %w", err)
		}
		proxy := "ssh " + strings.Join(common, " ") + " -W %h:%p " + User + "@" + t.Bastion
		args = append(args, "-o", "ProxyCommand="+proxy)
		dest = User + "@" + t.Node
	}
	args = append(args, opts...)
	args = append(args, dest)
	args = append(args, remote...)
	return args, nil
}

// Env is env with SSH_AUTH_SOCK set to sock (replacing any other), so a child ssh and the ssh
// its ProxyCommand starts find the private agent and not the user's. "" leaves env as it is.
func Env(env []string, sock string) []string {
	if sock == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "SSH_AUTH_SOCK=") {
			out = append(out, kv)
		}
	}
	return append(out, "SSH_AUTH_SOCK="+sock)
}
