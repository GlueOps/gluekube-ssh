package autoglue

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeAPI serves the AutoGlue endpoints the read path uses and records every request.
type fakeAPI struct {
	mu       sync.Mutex
	orgs     []Org
	clusters map[string][]ClusterRef // by org id
	details  map[string]Cluster      // by cluster id
	failOrg  map[string]int          // org id -> HTTP status for /clusters
	calls    []string                // "METHOD path org=<X-Org-ID>"
	keys     []string
}

func (f *fakeAPI) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		org := r.Header.Get("X-Org-ID")
		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" org="+org)
		f.keys = append(f.keys, r.Header.Get("X-API-KEY"))
		if r.Header.Get("X-API-KEY") != "good-key" {
			http.Error(w, `{"message":"invalid api key"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/me":
			_ = json.NewEncoder(w).Encode(Me{ID: "u1"})
		case r.URL.Path == "/orgs":
			_ = json.NewEncoder(w).Encode(f.orgs)
		case r.URL.Path == "/clusters":
			if st := f.failOrg[org]; st != 0 {
				http.Error(w, "boom", st)
				return
			}
			_ = json.NewEncoder(w).Encode(f.clusters[org])
		case strings.HasPrefix(r.URL.Path, "/clusters/"):
			id := strings.TrimPrefix(r.URL.Path, "/clusters/")
			cl, ok := f.details[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(cl)
		default:
			http.NotFound(w, r)
		}
	})
}

func newFake(t *testing.T, f *fakeAPI) *Client {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "good-key", "gluekube-ssh/test")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNormalizeEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://autoglue.glueopshosted.com/api/v1": "https://autoglue.glueopshosted.com/api/v1",
		" https://example.com/api/v1/ ":             "https://example.com/api/v1",
		"http://127.0.0.1:8080/api/v1":              "http://127.0.0.1:8080/api/v1",
		"http://localhost/api/v1":                   "http://localhost/api/v1",
		"http://[::1]:8080/api/v1":                  "http://[::1]:8080/api/v1",
	} {
		if got, err := NormalizeEndpoint(in); err != nil || got != want {
			t.Errorf("NormalizeEndpoint(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "autoglue", "http://example.com/api/v1", "ftp://example.com", "https://user:pw@example.com",
		"https://example.com/api/v1?x=1", "https://", "http://127.0.0.1.example.com",
	} {
		if got, err := NormalizeEndpoint(in); err == nil {
			t.Errorf("NormalizeEndpoint(%q) = %q, want an error", in, got)
		}
	}
}

func TestNewNeedsAKey(t *testing.T) {
	if _, err := New("https://example.com/api/v1", "", ""); err == nil {
		t.Fatal("empty key accepted")
	}
}

// Every call carries the key; org-scoped calls carry the org id; nothing else does.
func TestRequestsCarryTheKeyAndOrg(t *testing.T) {
	f := &fakeAPI{orgs: []Org{{ID: "o1", Name: "acme"}}, clusters: map[string][]ClusterRef{"o1": {{ID: "c1", Name: "a.acme"}}}}
	c := newFake(t, f)
	ctx := context.Background()
	if _, err := c.Me(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Orgs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Clusters(ctx, "o1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /me org=", "GET /orgs org=", "GET /clusters org=o1"}
	if strings.Join(f.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
}

// Regression for `curl -s`: a bad key is an error that says so, not an empty list.
func TestBadKeyIsAnErrorWithTheStatus(t *testing.T) {
	srv := httptest.NewServer((&fakeAPI{}).handler())
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "wrong-key", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Orgs(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 {
		t.Fatalf("err %v", err)
	}
	for _, s := range []string{"HTTP 401", "invalid api key", "check the profile's API key"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%q not in %q", s, err)
		}
	}
	if strings.Contains(err.Error(), "wrong-key") {
		t.Fatal("the API key is in the error")
	}
}

// Go would forward the X-API-KEY header to another host on a redirect: never follow one.
func TestRedirectIsNotFollowedSoTheKeyStaysHome(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-API-KEY") != ""
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/orgs", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "good-key", "")
	_, err := c.Orgs(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusFound || leaked {
		t.Fatalf("err %v leaked %v", err, leaked)
	}
}

func TestMeNeedsAnID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"hello":"world"}`)) }))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "k", "")
	if _, err := c.Me(context.Background()); err == nil || !strings.Contains(err.Error(), "no id") {
		t.Fatalf("err %v", err)
	}
}

// null and [] both come back as an empty, non-nil list (so -o json prints [], never null).
func TestEmptyAnswersAreNotNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`null`)) }))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "k", "")
	if o, err := c.Orgs(context.Background()); err != nil || o == nil || len(o) != 0 {
		t.Fatalf("%#v %v", o, err)
	}
	if cl, err := c.Clusters(context.Background(), "o"); err != nil || cl == nil || len(cl) != 0 {
		t.Fatalf("%#v %v", cl, err)
	}
}

func TestClusterDecodesBastionAndNodes(t *testing.T) {
	body := `{"id":"c1","name":"nonprod.acme.example","status":"ready",
	  "bastion_server":{"hostname":"bastion","status":"ready","public_ip_address":"1.2.3.4","private_ip_address":"10.0.0.2","ssh_key_id":"k0"},
	  "node_pools":[{"servers":[{"role":"master","hostname":"m1","status":"ready","public_ip_address":null,"private_ip_address":"10.0.0.3","ssh_key_id":"k1"}]},{"servers":[{"role":"worker","hostname":"w1"}]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "k", "")
	cl, err := c.Cluster(context.Background(), "o1", "c1")
	if err != nil {
		t.Fatal(err)
	}
	nodes := cl.Nodes()
	if cl.Bastion == nil || cl.Bastion.PublicIP != "1.2.3.4" || cl.Bastion.SSHKeyID != "k0" ||
		len(nodes) != 2 || nodes[0].Role != "master" || nodes[0].PublicIP != "" || nodes[0].PrivateIP != "10.0.0.3" || nodes[1].Hostname != "w1" {
		t.Fatalf("%+v", cl)
	}
	if n := (Cluster{}).Nodes(); n == nil || len(n) != 0 {
		t.Fatalf("Nodes() of an empty cluster is %#v", n)
	}
}

func resolveFake() *fakeAPI {
	return &fakeAPI{
		orgs: []Org{{ID: "o1", Name: "other.example"}, {ID: "o2", Name: "foobar.example"}, {ID: "o3", Name: "third.example"}},
		clusters: map[string][]ClusterRef{
			"o1": {{ID: "c1", Name: "dev.other.example"}},
			"o2": {{ID: "c2", Name: "nonprod.foobar.example"}, {ID: "c3", Name: "prod.foobar.example"}},
			"o3": {{ID: "c4", Name: "odd.name"}},
		},
		details: map[string]Cluster{
			"c2": {ID: "c2", Name: "nonprod.foobar.example", Status: "ready"},
			"c4": {ID: "c4", Name: "odd.name", Status: "ready"},
		},
	}
}

func clusterCalls(f *fakeAPI) []string {
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "GET /clusters") {
			out = append(out, c)
		}
	}
	return out
}

// The org the name points to is tried first: the common case is one /clusters call.
func TestResolveTriesTheNamedOrgFirst(t *testing.T) {
	f := resolveFake()
	c := newFake(t, f)
	r, err := Resolve(context.Background(), c, "nonprod.foobar.example", "")
	if err != nil || r.Org.ID != "o2" || r.Cluster.ID != "c2" || r.Cluster.Status != "ready" {
		t.Fatalf("%+v %v", r, err)
	}
	if got := strings.Join(clusterCalls(f), "|"); got != "GET /clusters org=o2|GET /clusters/c2 org=o2" {
		t.Fatalf("calls %s", got)
	}
}

// When the convention does not hold the other orgs are scanned in the API's order.
func TestResolveFallsThroughToTheOtherOrgs(t *testing.T) {
	f := resolveFake()
	c := newFake(t, f)
	r, err := Resolve(context.Background(), c, "odd.name", "")
	if err != nil || r.Org.ID != "o3" || r.Cluster.ID != "c4" {
		t.Fatalf("%+v %v", r, err)
	}
	if got := strings.Join(clusterCalls(f), "|"); got != "GET /clusters org=o1|GET /clusters org=o2|GET /clusters org=o3|GET /clusters/c4 org=o3" {
		t.Fatalf("calls %s", got)
	}
}

func TestResolveWithAnOrgOnlySearchesThatOrg(t *testing.T) {
	f := resolveFake()
	c := newFake(t, f)
	if _, err := Resolve(context.Background(), c, "dev.other.example", "foobar.example"); err == nil {
		t.Fatal("found a cluster outside the --org")
	}
	if got := strings.Join(clusterCalls(f), "|"); got != "GET /clusters org=o2" {
		t.Fatalf("calls %s", got)
	}
	var nf *NotFoundError
	_, err := Resolve(context.Background(), c, "x.y", "nope.example")
	if !errors.As(err, &nf) || nf.Kind != "org" || len(nf.Available) != 3 || nf.Available[0] != "foobar.example" {
		t.Fatalf("err %v", err)
	}
}

func TestResolveNotFoundListsTheClusters(t *testing.T) {
	c := newFake(t, resolveFake())
	_, err := Resolve(context.Background(), c, "missing.foobar.example", "")
	var nf *NotFoundError
	if !errors.As(err, &nf) || nf.Kind != "cluster" {
		t.Fatalf("err %v", err)
	}
	want := "dev.other.example,nonprod.foobar.example,odd.name,prod.foobar.example"
	if strings.Join(nf.Available, ",") != want {
		t.Fatalf("available %v", nf.Available)
	}
}

// An org that cannot be listed does not hide a cluster in another org, and when the cluster
// is not found the failure is reported (bash swallowed it and said "not found").
func TestResolveReportsOrgsThatFailed(t *testing.T) {
	f := resolveFake()
	f.failOrg = map[string]int{"o2": 500}
	c := newFake(t, f)
	if r, err := Resolve(context.Background(), c, "odd.name", ""); err != nil || r.Cluster.ID != "c4" {
		t.Fatalf("%+v %v", r, err)
	}
	_, err := Resolve(context.Background(), c, "nonprod.foobar.example", "")
	var nf *NotFoundError
	if !errors.As(err, &nf) || len(nf.ListErrors) != 1 || !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "foobar.example") {
		t.Fatalf("err %v", err)
	}
}

func TestResolveNoOrgsHintsAtTheKey(t *testing.T) {
	c := newFake(t, &fakeAPI{})
	if _, err := Resolve(context.Background(), c, "a.b", ""); err == nil || !strings.Contains(err.Error(), "no organizations") {
		t.Fatalf("err %v", err)
	}
}

// One odd server does not fail the whole cluster: a numeric or null field is "" and the server is
// left for the caller to drop (bash dropped such a server from the inventory and kept the rest).
func TestClusterToleratesOddServers(t *testing.T) {
	body := `{"id":"c1","name":"n","bastion_server":{"hostname":"b","public_ip_address":"203.0.113.10","ssh_key_id":"k1"},
	 "node_pools":[{"servers":[
	  {"role":"master","hostname":"m1","private_ip_address":"10.0.0.11","ssh_key_id":"k2"},
	  {"role":"worker","hostname":"numeric-ip","private_ip_address":12345,"ssh_key_id":"k2"},
	  {"role":null,"hostname":null,"status":"provisioning"},
	  {"role":7,"hostname":["x"],"private_ip_address":true},
	  null]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "k", "")
	cl, err := c.Cluster(context.Background(), "o", "c1")
	if err != nil {
		t.Fatal(err)
	}
	n := cl.Nodes()
	if len(n) != 5 || n[0].PrivateIP != "10.0.0.11" || n[1].Hostname != "numeric-ip" || n[1].PrivateIP != "" ||
		n[2].Hostname != "" || n[2].Status != "provisioning" || n[3].Role != "" || n[3].PrivateIP != "" || n[4] != (Server{}) {
		t.Fatalf("%+v", n)
	}
	if got := cl.Masters(); len(got) != 1 || got[0].Hostname != "m1" {
		t.Fatalf("%+v", got)
	}
	if cl.Bastion == nil || cl.Bastion.PublicIP != "203.0.113.10" {
		t.Fatalf("%+v", cl.Bastion)
	}
}

func TestActionsAndRunsDecode(t *testing.T) {
	var gotMethod, gotPath, gotOrg, gotKey string
	var gotBody []byte
	answers := map[string]string{
		"/admin/actions":                   `[{"id":"a1","label":"Upgrade","description":"Upgrade the cluster"},{"id":7,"label":"Reboot","description":null}]`,
		"/clusters/c1/actions/a1/runs":     `{"id":"r1","status":"queued","action":"Upgrade"}`,
		"/clusters/c1/runs":                `[{"id":"r1","action":"Upgrade","status":"running","created_at":"2026-01-11T09:44:10Z"},{"id":99,"action":null,"status":"failed"}]`,
		"/clusters/c1/runs/r1":             `{"id":"r1","action":"Upgrade","status":"failed","error":{"step":"drain","code":2},"created_at":"2026-01-11T09:44:10Z","updated_at":"2026-01-11T09:50:00Z","finished_at":null}`,
		"/clusters/c1/actions/a1%2Fx/runs": `{"id":"r2"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotOrg, gotKey = r.Method, r.URL.EscapedPath(), r.Header.Get("X-Org-ID"), r.Header.Get("X-API-KEY")
		gotBody, _ = io.ReadAll(r.Body)
		if body, ok := answers[gotPath]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "key-1", "")
	ctx := context.Background()

	acts, err := c.Actions(ctx, "o1")
	if err != nil || len(acts) != 2 || acts[0].ID != "a1" || acts[0].Description != "Upgrade the cluster" || acts[1].ID != "7" || acts[1].Description != "" ||
		gotMethod != "GET" || gotOrg != "o1" || gotKey != "key-1" {
		t.Fatalf("%+v %v (%s %s org=%s)", acts, err, gotMethod, gotPath, gotOrg)
	}

	// starting a run is a POST with no body, in the org, on the action's path
	run, err := c.StartRun(ctx, "o1", "c1", "a1")
	if err != nil || run.ID != "r1" || run.Status != "queued" || !run.Active() || gotMethod != "POST" || gotPath != "/clusters/c1/actions/a1/runs" || gotOrg != "o1" || len(gotBody) != 0 {
		t.Fatalf("%+v %v (%s %s org=%s body=%q)", run, err, gotMethod, gotPath, gotOrg, gotBody)
	}
	if run, err := c.StartRun(ctx, "o1", "c1", "a1/x"); err != nil || run.ID != "r2" || gotPath != "/clusters/c1/actions/a1%2Fx/runs" {
		t.Fatalf("an id is escaped into its path segment: %+v %v %s", run, err, gotPath)
	}

	runs, err := c.Runs(ctx, "o1", "c1")
	if err != nil || len(runs) != 2 || runs[0].Status != "running" || runs[0].CreatedAt != "2026-01-11T09:44:10Z" || runs[1].ID != "99" || runs[1].Action != "" || !runs[0].Active() || runs[1].Active() {
		t.Fatalf("%+v %v", runs, err)
	}

	// an error that is an object is shown as its JSON, a null time is ""
	r, err := c.Run(ctx, "o1", "c1", "r1")
	if err != nil || r.Error != `{"step":"drain","code":2}` || r.FinishedAt != "" || r.UpdatedAt != "2026-01-11T09:50:00Z" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := c.Run(ctx, "o1", "c1", "nope"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("err %v", err)
	}
}

// The API says why a run was not created: that reaches the caller, as an error either way.
func TestStartRunFailures(t *testing.T) {
	status, body := 409, `{"message":"a run is already in progress"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "k", "")
	_, err := c.StartRun(context.Background(), "o", "c", "a")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 409 || !strings.Contains(err.Error(), "a run is already in progress") {
		t.Fatalf("err %v", err)
	}
	status, body = 200, `{"message":"quota exceeded"}`
	if _, err := c.StartRun(context.Background(), "o", "c", "a"); err == nil || !strings.Contains(err.Error(), "no run id") || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("2xx without an id: %v", err)
	}
	status, body = 200, `[]`
	if _, err := c.StartRun(context.Background(), "o", "c", "a"); err == nil {
		t.Fatal("an array answer was accepted")
	}
	status, body = 200, `null`
	if acts, err := c.Actions(context.Background(), "o"); err != nil || acts == nil || len(acts) != 0 {
		t.Fatalf("null actions: %#v %v", acts, err)
	}
}
