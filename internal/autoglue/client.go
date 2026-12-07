// Package autoglue is the small client of the AutoGlue API that gluekube-ssh needs. It decodes
// only the fields the bash gluekube_ssh read with jq, and unlike `curl -s` it checks the HTTP
// status, so a bad key or endpoint is an error rather than empty output.
package autoglue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxBody caps what is read from a response.
const maxBody = 8 << 20

// NormalizeEndpoint checks an API endpoint (https, or http to this machine) and drops a
// trailing slash. The API key travels in a header, so a plain-http endpoint elsewhere is refused.
func NormalizeEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("endpoint %q is not a URL like https://host/api/v1", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("endpoint %q: http would send the API key unencrypted (use https)", raw)
		}
	default:
		return "", fmt.Errorf("endpoint %q: scheme must be https", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("endpoint %q must not have credentials, a query or a fragment", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// Client calls one AutoGlue API with one API key.
type Client struct {
	endpoint  string
	key       string
	userAgent string
	http      *http.Client
}

// New returns a client for endpoint (as stored in a profile) and apiKey.
func New(endpoint, apiKey, userAgent string) (*Client, error) {
	ep, err := NormalizeEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		return nil, errors.New("the profile has no API key")
	}
	return &Client{
		endpoint:  ep,
		key:       apiKey,
		userAgent: userAgent,
		http: &http.Client{
			Timeout: 30 * time.Second,
			// The API key is a custom header, which Go would forward to another host on a
			// redirect: never follow one, report it instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Endpoint is the normalised API endpoint.
func (c *Client) Endpoint() string { return c.endpoint }

// APIError is a non-2xx answer.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.Status)
	if t := http.StatusText(e.Status); t != "" {
		s += " " + t
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		s += " (check the profile's API key and endpoint)"
	}
	return s
}

func errorMessage(body []byte) string {
	var m struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &m) == nil {
		for _, s := range []string{m.Message, m.Error, m.Detail} {
			if s != "" {
				return s
			}
		}
	}
	s := strings.Join(strings.Fields(string(body)), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// get calls GET path (relative to the endpoint) and decodes the JSON answer into out.
// orgID, when set, is sent as X-Org-ID.
func (c *Client) get(ctx context.Context, path, orgID string, out any) error {
	return c.do(ctx, http.MethodGet, path, orgID, out)
}

// do calls the method on path (no request body: the API takes none of the calls we make) and
// decodes the JSON answer into out.
func (c *Client) do(ctx context.Context, method, path, orgID string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, nil)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("X-API-KEY", c.key)
	req.Header.Set("Accept", "application/json")
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if orgID != "" {
		req.Header.Set("X-Org-ID", orgID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("%s %s: read the answer: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: errorMessage(body)}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s %s: unexpected answer: %w", method, path, err)
	}
	return nil
}

// Me is GET /me: the user the API key belongs to. It is how a key is checked.
func (c *Client) Me(ctx context.Context) (Me, error) {
	var m Me
	if err := c.get(ctx, "/me", "", &m); err != nil {
		return Me{}, err
	}
	if m.ID == "" {
		return Me{}, errors.New("GET /me: the answer has no id (is the endpoint an AutoGlue API?)")
	}
	return m, nil
}

// Orgs is GET /orgs.
func (c *Client) Orgs(ctx context.Context) ([]Org, error) {
	orgs := []Org{}
	if err := c.get(ctx, "/orgs", "", &orgs); err != nil {
		return nil, err
	}
	if orgs == nil {
		orgs = []Org{}
	}
	return orgs, nil
}

// Clusters is GET /clusters in the org.
func (c *Client) Clusters(ctx context.Context, orgID string) ([]ClusterRef, error) {
	cl := []ClusterRef{}
	if err := c.get(ctx, "/clusters", orgID, &cl); err != nil {
		return nil, err
	}
	if cl == nil {
		cl = []ClusterRef{}
	}
	return cl, nil
}

// Cluster is GET /clusters/{id} in the org: the cluster with its bastion and nodes.
func (c *Client) Cluster(ctx context.Context, orgID, id string) (Cluster, error) {
	var cl Cluster
	if err := c.get(ctx, "/clusters/"+url.PathEscape(id), orgID, &cl); err != nil {
		return Cluster{}, err
	}
	return cl, nil
}

// SSHKey is GET /ssh/{id}?reveal=true in the org: the key with its private half. The caller
// puts it in an agent; it is never printed or written to disk.
func (c *Client) SSHKey(ctx context.Context, orgID, id string) (SSHKey, error) {
	var k SSHKey
	if err := c.get(ctx, "/ssh/"+url.PathEscape(id)+"?reveal=true", orgID, &k); err != nil {
		return SSHKey{}, err
	}
	if k.PrivateKey == "" {
		return SSHKey{}, fmt.Errorf("GET /ssh/%s: the answer has no private_key (is the key revealable with this API key?)", id)
	}
	return k, nil
}

// Actions is GET /admin/actions in the org: what can be run on a cluster.
func (c *Client) Actions(ctx context.Context, orgID string) ([]Action, error) {
	actions := []Action{}
	if err := c.get(ctx, "/admin/actions", orgID, &actions); err != nil {
		return nil, err
	}
	if actions == nil {
		actions = []Action{}
	}
	return actions, nil
}

// StartRun is POST /clusters/{id}/actions/{action}/runs: it queues a run of the action on the
// cluster. An answer without a run id is an error carrying the API's message.
func (c *Client) StartRun(ctx context.Context, orgID, clusterID, actionID string) (Run, error) {
	var r Run
	path := "/clusters/" + url.PathEscape(clusterID) + "/actions/" + url.PathEscape(actionID) + "/runs"
	if err := c.do(ctx, http.MethodPost, path, orgID, &r); err != nil {
		return Run{}, err
	}
	if r.ID == "" {
		msg := string(r.Message)
		if msg == "" {
			msg = "no message"
		}
		return Run{}, fmt.Errorf("POST %s: the answer has no run id: %s", path, msg)
	}
	return r, nil
}

// Runs is GET /clusters/{id}/runs: the cluster's runs, in the API's order.
func (c *Client) Runs(ctx context.Context, orgID, clusterID string) ([]Run, error) {
	runs := []Run{}
	if err := c.get(ctx, "/clusters/"+url.PathEscape(clusterID)+"/runs", orgID, &runs); err != nil {
		return nil, err
	}
	if runs == nil {
		runs = []Run{}
	}
	return runs, nil
}

// Run is GET /clusters/{id}/runs/{run}: one run with its error and times.
func (c *Client) Run(ctx context.Context, orgID, clusterID, runID string) (Run, error) {
	var r Run
	if err := c.get(ctx, "/clusters/"+url.PathEscape(clusterID)+"/runs/"+url.PathEscape(runID), orgID, &r); err != nil {
		return Run{}, err
	}
	if r.ID == "" {
		return Run{}, fmt.Errorf("GET /clusters/%s/runs/%s: the answer has no id", clusterID, runID)
	}
	return r, nil
}
