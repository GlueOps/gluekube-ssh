// Command gluekube-ssh reaches GlueKube clusters through AutoGlue: it lists orgs and
// clusters, opens ssh sessions through the bastion, fetches kubeconfigs, forwards the
// API port and starts the Ansible shell. It replaces the codespace's bash gluekube_ssh;
// see README.md.
package main

import (
	"os"

	"github.com/glueops/gluekube-ssh/internal/cmd"
)

// version and commit are set at build time: -ldflags="-X main.version=v1.2.3 -X main.commit=abc".
var (
	version = "dev"
	commit  = "local"
)

func main() { os.Exit(cmd.Main(version, commit)) }
