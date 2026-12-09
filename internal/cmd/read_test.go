package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

const goodKey = "sekret-key-123"

// fakeNow is the clock of the tests: an hour and a bit after the first fake run.
var fakeNow = time.Date(2026, 1, 11, 11, 5, 10, 0, time.UTC)

// fakeData is what the fake AutoGlue serves, as raw JSON by id.
type fakeData struct {
	orgs     string
	clusters map[string]string // org id -> /clusters answer
	details  map[string]string // cluster id -> /clusters/{id} answer
	keys     map[string]string // key id -> PEM private key ("" -> 403)
	sshCalls map[string]int    // key id -> times fetched

	actions    string                // /admin/actions answer
	actionOrgs []string              // X-Org-ID of each /admin/actions call
	startRun   map[string]fakeAnswer // action id -> answer to starting a run
	posts      []string              // "POST path org=<X-Org-ID>"
	runs       string                // /clusters/c2/runs answer
	runBodies  map[string][]string   // run id -> its detail answers, one per call (the last repeats)
	runGets    map[string]int        // run id -> detail calls
	hang       chan struct{}         // when set, /orgs waits for it to close or the client to give up
}

// fakeAnswer is an HTTP answer.
type fakeAnswer struct {
	code int
	body string
}

func defaultData(k0, k1 string) *fakeData {
	return &fakeData{
		orgs: `[{"id":"o1","name":"other.example"},{"id":"o2","name":"foobar.example"},{"id":"o3","name":"locked.example"}]`,
		clusters: map[string]string{
			"o1": `[]`,
			"o2": `[{"id":"c2","name":"nonprod.foobar.example"}]`,
		},
		details: map[string]string{
			"c2": `{"id":"c2","name":"nonprod.foobar.example","status":"ready",
			 "bastion_server":{"hostname":"bastion","status":"ready","public_ip_address":"203.0.113.9","private_ip_address":"10.0.0.2","ssh_key_id":"k0"},
			 "node_pools":[{"servers":[{"role":"MASTER","hostname":"m1","status":"ready","private_ip_address":"10.0.0.3","ssh_key_id":"k1"}]}]}`,
		},
		keys:     map[string]string{"k0": k0, "k1": k1},
		sshCalls: map[string]int{},

		actions: `[{"id":"act-up","label":"Upgrade Kubernetes","description":"Upgrade the cluster"},{"id":"act-reboot","label":"Reboot nodes","description":null},
		  {"id":"act-dup1","label":"Dup","description":"a"},{"id":"act-dup2","label":"Dup","description":"b"},{"id":"act-busy","label":"Busy","description":"always refused"},
		  {"id":"act-noid","label":"NoId","description":"answers without a run id"}]`,
		startRun: map[string]fakeAnswer{
			"act-up":     {200, `{"id":"run-1","status":"queued","action":"Upgrade Kubernetes"}`},
			"act-reboot": {200, `{"id":"run-2","status":"queued","action":"Reboot nodes"}`},
			"act-dup1":   {200, `{"id":"run-1","status":"queued"}`},
			"act-busy":   {409, `{"message":"a run is already in progress"}`},
			"act-noid":   {200, `{"message":"quota exceeded"}`},
		},
		runs: `[{"id":"run-1","action":"Upgrade Kubernetes","status":"succeeded","created_at":"2026-01-11T09:44:10Z"},
		  {"id":"run-2","action":"Reboot nodes","status":"running","created_at":"2026-01-11T11:00:00Z"},
		  {"id":"run-3","action":"Reboot nodes","status":"failed","created_at":"2026-01-10T08:00:00Z"}]`,
		runBodies: map[string][]string{
			"run-1": {`{"id":"run-1","action":"Upgrade Kubernetes","status":"succeeded","error":null,"created_at":"2026-01-11T09:44:10Z","updated_at":"2026-01-11T09:50:00Z","finished_at":"2026-01-11T09:50:00Z"}`},
			"run-2": {`{"id":"run-2","action":"Reboot nodes","status":"running","created_at":"2026-01-11T11:00:00Z","updated_at":"2026-01-11T11:01:00Z","finished_at":null}`},
			"run-3": {`{"id":"run-3","action":"Reboot nodes","status":"failed","error":"drain timed out","created_at":"2026-01-10T08:00:00Z","updated_at":"2026-01-10T08:10:00Z","finished_at":"2026-01-10T08:10:00Z"}`},
		},
		runGets: map[string]int{},
	}
}

func runBody(id, status string) string {
	return fmt.Sprintf(`{"id":%q,"action":"Upgrade Kubernetes","status":%q,"created_at":"2026-01-11T09:44:10Z"}`, id, status)
}

var (
	runStartRE  = regexp.MustCompile(`^/clusters/[^/]+/actions/([^/]+)/runs$`)
	runDetailRE = regexp.MustCompile(`^/clusters/c2/runs/([^/]+)$`)
)

// fakeAutoGlue answers the endpoints the commands use for goodKey and 401 for anything else.
func fakeAutoGlue(t *testing.T, d *fakeData) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("X-API-KEY") != goodKey {
			http.Error(w, `{"message":"invalid api key"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/me":
			_, _ = w.Write([]byte(`{"id":"u1"}`))
		case r.URL.Path == "/orgs":
			if d.hang != nil {
				mu.Unlock()
				select {
				case <-d.hang:
				case <-r.Context().Done():
				}
				mu.Lock()
			}
			_, _ = w.Write([]byte(d.orgs))
		case r.URL.Path == "/clusters":
			if body, ok := d.clusters[r.Header.Get("X-Org-ID")]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
			http.Error(w, "forbidden", http.StatusForbidden)
		case r.URL.Path == "/admin/actions":
			d.actionOrgs = append(d.actionOrgs, r.Header.Get("X-Org-ID"))
			_, _ = w.Write([]byte(d.actions))
		case runStartRE.MatchString(r.URL.Path):
			d.posts = append(d.posts, r.Method+" "+r.URL.Path+" org="+r.Header.Get("X-Org-ID"))
			ans, ok := d.startRun[runStartRE.FindStringSubmatch(r.URL.Path)[1]]
			if r.Method != http.MethodPost || !ok {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(ans.code)
			_, _ = w.Write([]byte(ans.body))
		case r.URL.Path == "/clusters/c2/runs":
			_, _ = w.Write([]byte(d.runs))
		case runDetailRE.MatchString(r.URL.Path):
			id := runDetailRE.FindStringSubmatch(r.URL.Path)[1]
			seq, ok := d.runBodies[id]
			if !ok || len(seq) == 0 {
				http.NotFound(w, r)
				return
			}
			d.runGets[id]++
			_, _ = w.Write([]byte(seq[0]))
			if len(seq) > 1 {
				d.runBodies[id] = seq[1:]
			}
		case strings.HasPrefix(r.URL.Path, "/clusters/"):
			body, ok := d.details[strings.TrimPrefix(r.URL.Path, "/clusters/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
		case strings.HasPrefix(r.URL.Path, "/ssh/"):
			id := strings.TrimPrefix(r.URL.Path, "/ssh/")
			d.sshCalls[id]++
			if r.URL.Query().Get("reveal") != "true" || r.Header.Get("X-Org-ID") == "" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			pem, ok := d.keys[id]
			if !ok || pem == "" {
				http.Error(w, `{"message":"no such key"}`, http.StatusForbidden)
				return
			}
			b, _ := json.Marshal(map[string]string{"id": id, "private_key": pem})
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// env is a temp profiles file, a fake API and a fake ssh; runIn runs the CLI against them.
type env struct {
	t        *testing.T
	ctx      context.Context // nil: Background; a test cancels it like Ctrl-C does
	path     string
	api      *httptest.Server
	data     *fakeData
	ssh      *fakeSSH
	docker   *fakeSSH // stands in for docker (same recorder)
	gh       *fakeSSH
	git      *fakeSSH
	procs    *fakeProcs
	agent    string // the key agent's base directory (short: unix sockets have a path limit)
	state    string
	workdir  string // the directory the Ansible shell would mount
	noDocker bool
	noGh     bool
	shells   []string // directories the menu opened a shell in
}

func newEnv(t *testing.T) *env {
	t.Helper()
	k0, _ := testKeyPEM(t)
	k1, _ := testKeyPEM(t)
	return newEnvData(t, defaultData(k0, k1))
}

func newEnvData(t *testing.T, d *fakeData) *env {
	t.Helper()
	agentDir, err := os.MkdirTemp("/tmp", "gk-agent-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(agentDir) })
	procs := newFakeProcs()
	e := &env{
		t: t, path: filepath.Join(t.TempDir(), "autoglue-ssh", "config.json"), api: fakeAutoGlue(t, d), data: d,
		ssh: newFakeSSH(t, procs), docker: newFakeSSH(t, procs), gh: newFakeSSH(t, procs), git: newFakeSSH(t, procs), procs: procs, agent: agentDir, state: filepath.Join(t.TempDir(), "state"),
		workdir: "/workspaces/proj",
	}
	return e
}

func (e *env) seed(profiles ...config.Profile) {
	e.t.Helper()
	if err := (config.Store{Path: e.path}).Save(config.File{Profiles: profiles}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) good(name string) config.Profile {
	return config.Profile{Name: name, APIKey: goodKey, APIEndpoint: e.api.URL}
}

func (e *env) runIn(stdin string, pr ui.Prompter, args ...string) (int, string, string) {
	e.t.Helper()
	ctx := e.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return runWithCtx(e.t, ctx, func(a *App) {
		a.ConfigPath = e.path
		a.In = strings.NewReader(stdin)
		a.Runner = e.ssh
		a.Docker = e.docker
		a.WorkDir = e.workdir
		a.Gh, a.Git = e.gh, e.git
		a.OpenShell = func(_ context.Context, dir string) error {
			e.shells = append(e.shells, dir)
			return nil
		}
		a.Now = func() time.Time { return fakeNow }
		a.PollInterval = 2 * time.Millisecond
		a.LookPath = func(name string) (string, error) {
			if (name == "docker" && e.noDocker) || (name == "gh" && e.noGh) {
				return "", fmt.Errorf("not found")
			}
			return "/usr/bin/" + name, nil
		}
		a.AgentDir = e.agent
		a.StateDir = e.state
		a.Procs = e.procs.ops()
		a.ForwardWait = 2 * time.Second
		if pr != nil {
			a.Prompt = pr
		}
	}, args...)
}

func (e *env) file() config.File {
	e.t.Helper()
	f, err := (config.Store{Path: e.path}).Load()
	if err != nil {
		e.t.Fatal(err)
	}
	return f
}

func mustJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("stdout is not one JSON object: %v %q", err, s)
	}
	return m
}

func noKeyIn(t *testing.T, outs ...string) {
	t.Helper()
	for _, o := range outs {
		if strings.Contains(o, goodKey) || strings.Contains(o, "wrong-key") {
			t.Fatalf("an API key is in the output: %q", o)
		}
	}
}

func TestProfileAddChecksTheKeyAndSavesItPrivately(t *testing.T) {
	e := newEnv(t)
	code, out, errs := e.runIn(goodKey+"\n", nil, "profile", "add", "nonprod", "--endpoint", e.api.URL, "--api-key-stdin", "-o", "json")
	res := mustJSON(t, out)
	if code != 0 || res["name"] != "nonprod" || res["verified"] != true || res["saved"] != true {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	noKeyIn(t, out, errs)
	f := e.file()
	if p, ok := f.Find("nonprod"); !ok || p.APIKey != goodKey || p.APIEndpoint != e.api.URL {
		t.Fatalf("%+v", f)
	}
	if st, _ := os.Stat(e.path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
}

func TestProfileAddAtATerminalAsksForTheKey(t *testing.T) {
	e := newEnv(t)
	pr := &ui.Script{Answers: []string{goodKey}}
	code, _, errs := e.runIn("", pr, "profile", "add", "nonprod", "--endpoint", e.api.URL)
	if code != 0 || len(pr.Asked) != 1 || !strings.HasPrefix(pr.Asked[0], "PASSWORD") {
		t.Fatalf("exit %d asked %v %q", code, pr.Asked, errs)
	}
	noKeyIn(t, errs)
	if _, ok := e.file().Find("nonprod"); !ok {
		t.Fatal("not saved")
	}
}

// Nothing is saved when the API refuses the key, and the key is not echoed back.
func TestProfileAddWithABadKeySavesNothing(t *testing.T) {
	e := newEnv(t)
	code, out, errs := e.runIn("wrong-key\n", nil, "profile", "add", "nonprod", "--endpoint", e.api.URL, "--api-key-stdin", "-o", "json")
	if code != 1 || !strings.Contains(mustJSON(t, out)["error"].(string), "HTTP 401") || !strings.Contains(errs, "nothing saved") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	noKeyIn(t, out, errs)
	if _, err := os.Stat(e.path); err == nil {
		t.Fatal("a config file was written")
	}
}

func TestProfileAddUsageErrors(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("taken"))
	for name, args := range map[string][]string{
		"no terminal, no --api-key-stdin": {"profile", "add", "x", "--endpoint", e.api.URL},
		"empty stdin":                     {"profile", "add", "x", "--endpoint", e.api.URL, "--api-key-stdin"},
		"no endpoint":                     {"profile", "add", "x", "--api-key-stdin"},
		"plain http to a remote host":     {"profile", "add", "x", "--endpoint", "http://example.com/api/v1", "--api-key-stdin"},
		"bad name":                        {"profile", "add", "a b", "--endpoint", e.api.URL, "--api-key-stdin"},
		"duplicate":                       {"profile", "add", "taken", "--endpoint", e.api.URL, "--api-key-stdin"},
		"no name":                         {"profile", "add", "--endpoint", e.api.URL},
	} {
		stdin := ""
		if name != "empty stdin" {
			stdin = goodKey
		}
		if code, out, errs := e.runIn(stdin, nil, args...); code != ExitUsage || out != "" || errs == "" {
			t.Errorf("%s: exit %d out %q err %q, want exit 2", name, code, out, errs)
		}
	}
	if n := len(e.file().Profiles); n != 1 {
		t.Fatalf("%d profiles after the failures", n)
	}
}

func TestProfileAddAliasesAndNoVerify(t *testing.T) {
	e := newEnv(t)
	code, out, _ := e.runIn("whatever", nil, "profile", "add", "p", "--endpoint", "prod", "--api-key-stdin", "--no-verify", "-o", "json")
	if res := mustJSON(t, out); code != 0 || res["verified"] != false || res["api_endpoint"] != config.ProdEndpoint {
		t.Fatalf("exit %d %q", code, out)
	}
	if code, _, _ := e.runIn("whatever", nil, "profile", "add", "q", "--endpoint", "NonProd", "--api-key-stdin", "--no-verify"); code != 0 {
		t.Fatal(code)
	}
	if p, _ := e.file().Find("q"); p.APIEndpoint != config.NonprodEndpoint {
		t.Fatalf("%+v", p)
	}
}

// profile list never prints a key, in either form.
func TestProfileListNeverPrintsKeys(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("a"), e.good("b"))
	code, out, errs := e.runIn("", nil, "profile", "list", "-o", "json")
	res := mustJSON(t, out)
	if profs, _ := res["profiles"].([]any); code != 0 || len(profs) != 2 {
		t.Fatalf("exit %d %q", code, out)
	}
	noKeyIn(t, out, errs)
	code, out, errs = e.runIn("", nil, "profile", "list")
	if code != 0 || !strings.HasPrefix(out, "NAME") || !strings.Contains(out, e.api.URL) {
		t.Fatalf("exit %d %q", code, out)
	}
	noKeyIn(t, out, errs)

	empty := newEnv(t)
	if code, out, _ := empty.runIn("", nil, "profile", "list", "-o", "json"); code != 0 || !strings.Contains(out, `"profiles": []`) {
		t.Fatalf("exit %d %q", code, out)
	}
}

func TestProfileRemoveConfirmsAndNeedsYesWithoutATerminal(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("a"), e.good("b"))

	// no terminal: refuses, nothing deleted
	if code, _, errs := e.runIn("", nil, "profile", "remove", "a"); code != ExitUsage || !strings.Contains(errs, "--yes") || len(e.file().Profiles) != 2 {
		t.Fatalf("exit %d %q", code, errs)
	}
	// declined at a terminal: exit 3, and -o json still says so on stdout
	pr := &ui.Script{Answers: []string{"no"}}
	code, out, _ := e.runIn("", pr, "profile", "remove", "a", "-o", "json")
	if code != ExitDeclined || mustJSON(t, out)["error"] == nil || len(e.file().Profiles) != 2 {
		t.Fatalf("exit %d %q", code, out)
	}
	// the environment does not approve
	t.Setenv("GLUEKUBE_SSH_YES", "1")
	if code, _, _ := e.runIn("", nil, "profile", "remove", "a"); code != ExitUsage || len(e.file().Profiles) != 2 {
		t.Fatalf("exit %d", code)
	}
	// --yes works without a terminal
	if code, out, _ := e.runIn("", nil, "profile", "remove", "a", "--yes", "-o", "json"); code != 0 || mustJSON(t, out)["removed"] != true {
		t.Fatalf("exit %d %q", code, out)
	}
	if f := e.file(); len(f.Profiles) != 1 || f.Profiles[0].Name != "b" {
		t.Fatalf("%+v", f)
	}
	// an unknown profile is a usage error, before anything is asked
	pr = &ui.Script{}
	if code, _, _ := e.runIn("", pr, "profile", "remove", "nope"); code != ExitUsage || len(pr.Asked) != 0 {
		t.Fatalf("exit %d asked %v", code, pr.Asked)
	}
}

func TestProfileSelection(t *testing.T) {
	e := newEnv(t)

	// none: points at `profile add`
	if code, _, errs := e.runIn("", nil, "org", "list"); code != ExitUsage || !strings.Contains(errs, "profile add") {
		t.Fatalf("no profiles: exit %d %q", code, errs)
	}
	// exactly one: used without --profile
	e.seed(e.good("only"))
	if code, out, errs := e.runIn("", nil, "org", "list", "-o", "json"); code != 0 {
		t.Fatalf("one profile: exit %d %q %q", code, out, errs)
	}
	// several: --profile is required and the names are listed (never a pick)
	e.seed(e.good("prod"), e.good("nonprod"))
	code, out, errs := e.runIn("", nil, "org", "list", "-o", "json")
	if code != ExitUsage || !strings.Contains(errs, "prod, nonprod") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("several: exit %d %q %q", code, out, errs)
	}
	if code, _, errs := e.runIn("", nil, "org", "list", "--profile", "typo"); code != ExitUsage || !strings.Contains(errs, `"typo" not found`) {
		t.Fatalf("typo: exit %d %q", code, errs)
	}
	// flag and environment both select
	if code, _, _ := e.runIn("", nil, "org", "list", "--profile", "nonprod"); code != 0 {
		t.Fatal(code)
	}
	t.Setenv("GLUEKUBE_SSH_PROFILE", "prod")
	if code, _, _ := e.runIn("", nil, "org", "list"); code != 0 {
		t.Fatal(code)
	}
}

func TestOrgListJSON(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	code, out, _ := e.runIn("", nil, "org", "list", "-o", "json")
	orgs, _ := mustJSON(t, out)["orgs"].([]any)
	if code != 0 || len(orgs) != 3 || orgs[1].(map[string]any)["name"] != "foobar.example" || orgs[1].(map[string]any)["id"] != "o2" {
		t.Fatalf("exit %d %q", code, out)
	}
	if code, out, _ := e.runIn("", nil, "org", "list"); code != 0 || !strings.HasPrefix(out, "NAME") || !strings.Contains(out, "foobar.example") {
		t.Fatalf("text: exit %d %q", code, out)
	}
}

// A bad key is exit 1 with the status in the error, on stdout as JSON when asked for.
func TestAPIFailureIsExit1WithTheErrorInJSON(t *testing.T) {
	e := newEnv(t)
	e.seed(config.Profile{Name: "p", APIKey: "wrong-key", APIEndpoint: e.api.URL})
	code, out, errs := e.runIn("", nil, "cluster", "list", "-o", "json")
	if msg, _ := mustJSON(t, out)["error"].(string); code != 1 || !strings.Contains(msg, "HTTP 401") {
		t.Fatalf("exit %d %q", code, out)
	}
	noKeyIn(t, out, errs)
	if code, out, _ := e.runIn("", nil, "cluster", "list"); code != 1 || out != "" {
		t.Fatalf("text: exit %d %q", code, out)
	}
}

func TestClusterList(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	// all orgs: the locked one is skipped, named in errors, and does not hide the rest
	code, out, errs := e.runIn("", nil, "cluster", "list", "-o", "json")
	res := mustJSON(t, out)
	cl, _ := res["clusters"].([]any)
	errList, _ := res["errors"].([]any)
	if code != 0 || len(cl) != 1 || cl[0].(map[string]any)["name"] != "nonprod.foobar.example" || cl[0].(map[string]any)["org"] != "foobar.example" ||
		len(errList) != 1 || !strings.Contains(errList[0].(string), "locked.example") || !strings.Contains(errs, "skipped") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	// --org: only that org; an org with no clusters is [] not null
	code, out, _ = e.runIn("", nil, "cluster", "list", "--org", "other.example", "-o", "json")
	if code != 0 || !strings.Contains(out, `"clusters": []`) || !strings.Contains(out, `"errors": []`) {
		t.Fatalf("exit %d %q", code, out)
	}
	// --org that fails is an error, not a skip
	if code, _, _ := e.runIn("", nil, "cluster", "list", "--org", "locked.example"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	// unknown --org
	if code, out, errs := e.runIn("", nil, "cluster", "list", "--org", "nope", "-o", "json"); code != 1 || !strings.Contains(errs, "foobar.example") || mustJSON(t, out)["error"] == nil {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	code, out, _ = e.runIn("", nil, "cluster", "list", "--org", "foobar.example")
	if code != 0 || !strings.HasPrefix(out, "CLUSTER") || !strings.Contains(out, "nonprod.foobar.example") {
		t.Fatalf("text: exit %d %q", code, out)
	}
}

func TestClusterShow(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	code, out, errs := e.runIn("", nil, "cluster", "show", "nonprod.foobar.example", "-o", "json")
	res := mustJSON(t, out)
	bastion, _ := res["bastion"].(map[string]any)
	nodes, _ := res["nodes"].([]any)
	if code != 0 || res["name"] != "nonprod.foobar.example" || res["org"] != "foobar.example" || res["org_id"] != "o2" || res["status"] != "ready" ||
		bastion["role"] != "bastion" || bastion["public_ip"] != "203.0.113.9" || bastion["ssh_key_id"] != "k0" ||
		len(nodes) != 1 || nodes[0].(map[string]any)["role"] != "MASTER" || nodes[0].(map[string]any)["private_ip"] != "10.0.0.3" || nodes[0].(map[string]any)["public_ip"] != "" {
		t.Fatalf("exit %d %q", code, out)
	}
	if !strings.Contains(errs, "Resolving cluster") {
		t.Fatalf("progress belongs on stderr: %q", errs)
	}

	code, out, _ = e.runIn("", nil, "cluster", "show", "nonprod.foobar.example")
	for _, want := range []string{"cluster  nonprod.foobar.example", "org      foobar.example", "bastion", "203.0.113.9", "master", "10.0.0.3"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("text %q missing from exit %d %q", want, code, out)
		}
	}
}

func TestClusterShowNotFoundAndUsage(t *testing.T) {
	e := newEnv(t)
	e.seed(e.good("p"))
	code, out, errs := e.runIn("", nil, "cluster", "show", "missing.foobar.example", "-o", "json")
	if code != 1 || !strings.Contains(errs, "nonprod.foobar.example") || !strings.Contains(mustJSON(t, out)["error"].(string), "not found") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	for _, args := range [][]string{{"cluster", "show"}, {"cluster", "show", "a", "b"}, {"cluster", "show", "  "}, {"cluster", "chek"}, {"org", "list", "extra"}} {
		if code, out, _ := e.runIn("", nil, args...); code != ExitUsage || out != "" {
			t.Errorf("%v: exit %d out %q, want exit 2", args, code, out)
		}
	}
}
