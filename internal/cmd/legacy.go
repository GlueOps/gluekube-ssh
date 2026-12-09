package cmd

import (
	"fmt"
	"strings"

	"github.com/glueops/gluekube-ssh/internal/ui"
)

// legacyArgs rewrites the bash script's headless form,
//
//	gluekube_ssh --profile <name> --cluster <fqdn> --kubectl|--ansible [--org <name>]
//
// into the subcommand it became (`kubectl <fqdn> --profile ...`), so existing habits and docs keep
// working. Only a command line that starts with a flag and has --cluster/--kubectl/--ansible is
// rewritten; anything else, including every new-style command, is returned as it is. Flags the old
// script did not have (-o json, --yes, --local-port, ...) are passed through to the new command.
func legacyArgs(args []string) ([]string, error) {
	if len(args) == 0 || !strings.HasPrefix(args[0], "-") {
		return args, nil
	}
	var cluster, profile, org string
	var kubectl, ansible, sawCluster bool
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" { // what follows is a remote command's own words, not ours
			rest = append(rest, args[i:]...)
			break
		}
		name, val, hasVal := strings.Cut(a, "=")
		switch name {
		case "--cluster", "--profile", "--org":
			if !hasVal {
				if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
					return args, ui.Usage(fmt.Errorf("%s requires a value", name))
				}
				i++
				val = args[i]
			}
			switch name {
			case "--cluster":
				cluster, sawCluster = val, true
			case "--profile":
				profile = val
			case "--org":
				org = val
			}
		case "--kubectl", "--ansible":
			if hasVal {
				rest = append(rest, a)
				continue
			}
			if name == "--kubectl" {
				kubectl = true
			} else {
				ansible = true
			}
		default:
			rest = append(rest, a)
		}
	}
	if !sawCluster && !kubectl && !ansible {
		return args, nil // not the legacy form
	}
	switch {
	case kubectl && ansible:
		return args, ui.Usage(fmt.Errorf("--kubectl and --ansible are mutually exclusive"))
	case !kubectl && !ansible:
		return args, ui.Usage(fmt.Errorf("--cluster needs an action: --kubectl or --ansible (or use the subcommands: gluekube-ssh kubectl|ansible <cluster>)"))
	case !sawCluster:
		return args, ui.Usage(fmt.Errorf("--kubectl and --ansible need --cluster <fqdn>"))
	case profile == "":
		return args, ui.Usage(fmt.Errorf("--cluster needs --profile <name>"))
	}
	action := "kubectl"
	if ansible {
		action = "ansible"
	}
	out := []string{action, cluster, "--profile", profile}
	if org != "" {
		out = append(out, "--org", org)
	}
	return append(out, rest...), nil
}
