package cmd

import (
	"io"
	"strings"
	"testing"

	"github.com/glueops/gluekube-ssh/internal/ansible"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

// dockerEnv is the -e NAME=VALUE pairs of a recorded docker run.
func dockerEnv(r sshRun) map[string]string { return envArgs(r.Args) }

func envArgs(args []string) map[string]string {
	m := map[string]string{}
	for i, a := range args {
		if a == "-e" && i+1 < len(args) {
			if k, v, ok := strings.Cut(args[i+1], "="); ok {
				m[k] = v
			}
		}
	}
	return m
}

func countOf(env []string, prefix string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			n++
		}
	}
	return n
}

func TestAnsibleShellStartsTheContainer(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	// at a terminal: an interactive shell
	code, out, errs := e.runIn("", &ui.Script{}, "ansible", fqdn, "--profile", "p")
	if code != 0 || out != "" {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if len(e.docker.runs) != 1 {
		t.Fatalf("%d docker runs", len(e.docker.runs))
	}
	r := e.docker.runs[0]
	j := strings.Join(r.Args, "\n")
	if !strings.HasPrefix(j, "run\n-i\n-t\n--rm\n--init\n--hostname\ngluekube-ansible\n--tmpfs\n/home/ansible/.ssh:rw,mode=0700,uid=1000,gid=1000\n-v\n/workspaces/proj:/work\n-w\n/work\n") {
		t.Fatalf("argv:\n%s", j[:300])
	}
	if tail := r.Args[len(r.Args)-4:]; tail[0] != ansible.Image || tail[1] != "python3" {
		t.Fatalf("tail %v", tail)
	}
	env := dockerEnv(r)
	if env["AUTOGLUE_ENDPOINT"] != e.api.URL || env["AUTOGLUE_ORG_ID"] != "o2" || env["GLUEKUBE_CLUSTER_NAME"] != fqdn ||
		env["GLUEKUBE_SSH_KEY_IDS"] != "k0 k1" || env["GLUEKUBE_BASTION_KEY_FIRST"] != "1" || env["GLUEKUBE_BASTION_HOST"] != "203.0.113.9" ||
		env["GLUEKUBE_WORK_MOUNTED"] != "1" || env["GLUEKUBE_BOOTSTRAP_PY"] != ansible.Bootstrap {
		t.Fatalf("env %v", env)
	}
	if _, ok := env["GLUEKUBE_BANNER"]; ok {
		t.Fatal("the banner is off for an interactive shell")
	}
	if !strings.Contains(env["GLUEKUBE_INVENTORY_YML"], `"masters":{"hosts":{"m1":{"ansible_host":"10.0.0.3"}}`) ||
		!strings.Contains(env["GLUEKUBE_INVENTORY_YML"], `"ansible_host":"203.0.113.9"`) {
		t.Fatalf("inventory %s", env["GLUEKUBE_INVENTORY_YML"])
	}

	// the API key reaches docker only through its environment, by name; the private keys not at all
	if countOf(r.Env, "AUTOGLUE_API_KEY="+goodKey) != 1 || countOf(r.Env, "AUTOGLUE_API_KEY=") != 1 {
		t.Fatalf("docker env: %v", r.Env)
	}
	for i, a := range r.Args {
		if strings.Contains(a, goodKey) || a == "AUTOGLUE_API_KEY="+goodKey {
			t.Fatalf("argv[%d] has the API key", i)
		}
	}
	if len(e.data.sshCalls) != 0 {
		t.Fatalf("the CLI fetched private keys (the container does that): %v", e.data.sshCalls)
	}
	if len(agentDirsLeft(e)) != 0 || e.ssh.runCount() != 0 {
		t.Fatal("an ssh agent or ssh was started for the Ansible shell")
	}
	noSecrets(t, out, errs, strings.Join(r.Args, "\n"))
	if r.Stdin == nil {
		t.Fatal("stdin is not passed to the container")
	}
}

func TestAnsibleWorkDirIsMountedOnlyUnderWorkspaces(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.workdir = "/home/vscode/proj"
	code, _, errs := e.runIn("", nil, "ansible", fqdn, "--profile", "p")
	r := e.docker.runs[0]
	if code != 0 || strings.Contains(strings.Join(r.Args, "\n"), "\n-v\n") || dockerEnv(r)["GLUEKUBE_WORK_MOUNTED"] != "0" ||
		!strings.Contains(strings.Join(r.Args, "\n"), "-w\n/home/ansible\n") || !strings.Contains(errs, "is not under /workspaces") {
		t.Fatalf("exit %d %q\n%v", code, errs, r.Args)
	}
	// without a terminal there is no -t, and piped commands still flow in
	if strings.Contains(strings.Join(r.Args, "\n"), "\n-t\n") {
		t.Fatal("-t without a terminal")
	}
}

// A command after -- runs in the shell and the container exits: its output alone is on stdout.
func TestAnsibleRunsACommand(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	var stdin string
	e.docker.onRun = func(r sshRun) (int, string, string) {
		b, _ := io.ReadAll(r.Stdin.(io.Reader))
		stdin = string(b)
		return 0, "node-1\nnode-2\n", "note on stderr\n"
	}
	code, out, errs := e.runIn("pretend this is data piped to us\n", &ui.Script{}, "ansible", fqdn, "--profile", "p", "--", "ansible", "all", "-m", "raw", "-a", "hostname")
	if code != 0 || out != "node-1\nnode-2\n" || !strings.Contains(errs, "note on stderr") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if stdin != "ansible all -m raw -a hostname\n" {
		t.Fatalf("the shell was given %q", stdin)
	}
	r := e.docker.runs[0]
	if strings.Contains(strings.Join(r.Args, "\n"), "\n-t\n") || dockerEnv(r)["GLUEKUBE_BANNER"] != "none" {
		t.Fatalf("a command runs without a terminal and without the banner: %v", r.Args)
	}

	// one string is a shell command line, as typed
	e.runIn("", nil, "ansible", fqdn, "--profile", "p", "--", "ansible workers -m raw -a 'df -h /' | head -n 3")
	if stdin != "ansible workers -m raw -a 'df -h /' | head -n 3\n" {
		t.Fatalf("the shell was given %q", stdin)
	}
}

func TestAnsibleJSONAndExitStatus(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.docker.onRun = func(sshRun) (int, string, string) { return 0, "ok\n", "" }
	code, out, errs := e.runIn("", nil, "ansible", fqdn, "--profile", "p", "-o", "json", "--", "true")
	res := mustJSON(t, out)
	if code != 0 || res["stdout"] != "ok\n" || res["exit_code"] != float64(0) || res["cluster"] != fqdn || res["org"] != "foobar.example" ||
		res["image"] != ansible.Image || res["error"] != "" || res["truncated"] != false {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	for _, tc := range []struct {
		code int
		want string
	}{{3, "status 3"}, {1, "status 1"}, {137, "signal 9"}, {125, "could not run the container"}} {
		e.docker.onRun = func(sshRun) (int, string, string) { return tc.code, "partial\n", "err\n" }
		code, out, _ := e.runIn("", nil, "ansible", fqdn, "--profile", "p", "-o", "json", "--", "false")
		res := mustJSON(t, out) // one object
		if code != 1 || res["exit_code"] != float64(tc.code) || !strings.Contains(res["error"].(string), tc.want) || res["stdout"] != "partial\n" || res["stderr"] != "err\n" {
			t.Errorf("%d: exit %d %q", tc.code, code, out)
		}
	}
	// text mode: the same, as an error on stderr
	e.docker.onRun = func(sshRun) (int, string, string) { return 3, "", "" }
	if code, _, errs := e.runIn("", nil, "ansible", fqdn, "--profile", "p", "--", "false"); code != 1 || !strings.Contains(errs, "status 3") {
		t.Fatalf("exit %d %q", code, errs)
	}
	// a pipe of commands: the last one's status counts; an interactive shell's own status does not
	if code, _, _ := e.runIn("false\n", nil, "ansible", fqdn, "--profile", "p"); code != 1 {
		t.Fatalf("piped: exit %d", code)
	}
	if code, _, _ := e.runIn("", &ui.Script{}, "ansible", fqdn, "--profile", "p"); code != 0 {
		t.Fatalf("interactive: exit %d", code)
	}
	// ... but docker failing is one in every case
	e.docker.onRun = func(sshRun) (int, string, string) { return 125, "", "Cannot connect to the Docker daemon" }
	if code, _, errs := e.runIn("", &ui.Script{}, "ansible", fqdn, "--profile", "p"); code != 1 || !strings.Contains(errs, "daemon") {
		t.Fatalf("docker failure: exit %d %q", code, errs)
	}
}

// Nothing is started, and no API call made, when docker is missing; hostile data is refused first.
func TestAnsibleRefusalsRunNoContainer(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	e.noDocker = true
	code, out, errs := e.runIn("", nil, "ansible", fqdn, "--profile", "p", "-o", "json", "--", "id")
	if code != 1 || !strings.Contains(errs, "docker is required") || e.docker.runCount() != 0 || mustJSON(t, out)["error"] == nil {
		t.Fatalf("no docker: exit %d %q %q", code, out, errs)
	}

	for name, tc := range map[string]struct{ from, to, want string }{
		"hostile bastion": {`"public_ip_address":"203.0.113.9"`, `"public_ip_address":"203.0.113.9; rm -rf /"`, "Bastion address"},
		"no bastion":      {`"public_ip_address":"203.0.113.9"`, `"public_ip_address":""`, "no bastion"},
		"hostile cluster": {`"name":"nonprod.foobar.example","status"`, `"name":"evil'$(id).acme","status"`, "cluster name"},
		"hostile key id":  {`"ssh_key_id":"k1"`, `"ssh_key_id":"k1/../x"`, "ssh key id"},
		"no keys at all":  {`"ssh_key_id":"k1"`, `"ssh_key_id":""`, ""},
	} {
		k0, _ := testKeyPEM(t)
		d := defaultData(k0, k0)
		if !strings.Contains(d.details["c2"], tc.from) {
			t.Fatalf("%s: no %q in fixture", name, tc.from)
		}
		d.details["c2"] = strings.Replace(d.details["c2"], tc.from, tc.to, 1)
		if name == "no keys at all" {
			d.details["c2"] = strings.Replace(d.details["c2"], `"ssh_key_id":"k0"`, `"ssh_key_id":""`, 1)
		}
		x := newEnvData(t, d)
		x.seed(x.good("p"))
		code, _, errs := x.runIn("", nil, "ansible", fqdn, "--profile", "p")
		wantErr := tc.want
		if name == "no keys at all" {
			wantErr = "no SSH key ids"
		}
		if code != 1 || !strings.Contains(strings.ToLower(errs), strings.ToLower(wantErr)) || x.docker.runCount() != 0 {
			t.Errorf("%s: exit %d %q runs %d", name, code, errs, x.docker.runCount())
		}
	}
}

func TestAnsibleNoMux(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	check := func(label string, want bool, args ...string) {
		t.Helper()
		e.docker.runs = nil
		code, _, errs := e.runIn("", nil, append([]string{"ansible", fqdn, "--profile", "p"}, args...)...)
		if code != 0 || len(e.docker.runs) != 1 {
			t.Fatalf("%s: exit %d %q", label, code, errs)
		}
		env := dockerEnv(e.docker.runs[0])
		off := env["GLUEKUBE_BASTION_HOST"] == "" && !strings.Contains(env["GLUEKUBE_INVENTORY_YML"], "ControlPath") && !strings.Contains(env["GLUEKUBE_SSH_CONFIG"], "ControlMaster")
		if off != want || strings.Contains(errs, "multiplexing disabled") != want {
			t.Errorf("%s: mux off = %v, want %v (%q)", label, off, want, errs)
		}
	}
	check("default", false)
	check("flag", true, "--no-mux")
	t.Setenv("GLUEKUBE_SSH_NO_MUX", "1") // the bash script's switch
	check("env", true)
	t.Setenv("GLUEKUBE_SSH_NO_MUX", "0")
	check("env 0", false)
}

func TestAnsibleImageNeedsNoProfileOrCluster(t *testing.T) {
	e := newEnv(t) // no profiles file at all
	code, text, _ := e.runIn("", nil, "ansible", "image")
	// the one line developer-setup.sh pulls: nothing else on stdout
	if code != 0 || text != ansible.Image+"\n" || e.docker.runCount() != 0 {
		t.Fatalf("exit %d %q", code, text)
	}
	code, out, _ := e.runIn("", nil, "ansible", "image", "-o", "json")
	if res := mustJSON(t, out); code != 0 || res["image"] != ansible.Image {
		t.Fatalf("exit %d %q", code, out)
	}
}

func TestAnsibleUsageErrorsRunNothing(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	for name, args := range map[string][]string{
		"no cluster":                {"ansible"},
		"-o json without a command": {"ansible", fqdn, "-o", "json"},
		"command without --":        {"ansible", fqdn, "uptime"},
		"image with an argument":    {"ansible", "image", "extra"},
	} {
		if code, _, _ := e.runIn("", nil, append(args, "--profile", "p")...); code != ExitUsage {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if e.docker.runCount() != 0 {
		t.Fatal("docker ran for a usage error")
	}
}

// The old headless form, with the action it could not map before.
func TestLegacyAnsibleFormRunsTheShell(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("nonprod"))
	code, _, errs := e.runIn("", nil, "--profile", "nonprod", "--cluster", fqdn, "--ansible", "--org", "foobar.example")
	if code != 0 || e.docker.runCount() != 1 || dockerEnv(e.docker.runs[0])["GLUEKUBE_CLUSTER_NAME"] != fqdn {
		t.Fatalf("exit %d %q", code, errs)
	}
	if code, _, _ := e.runIn("", nil, "--profile", "nonprod", "--cluster", fqdn, "--ansible", "--kubectl"); code != ExitUsage {
		t.Fatalf("both actions: exit %d", code)
	}
}
