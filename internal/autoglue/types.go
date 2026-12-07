package autoglue

import (
	"encoding/json"
	"strings"
)

// Me is the user an API key belongs to (GET /me).
type Me struct {
	ID string `json:"id"`
}

// Org is an AutoGlue organisation (GET /orgs).
type Org struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ClusterRef is a cluster in a list (GET /clusters).
type ClusterRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Server is the bastion or a node of a cluster. A missing address or key is "".
type Server struct {
	Role      string `json:"role"`
	Hostname  string `json:"hostname"`
	Status    string `json:"status"`
	PublicIP  string `json:"public_ip_address"`
	PrivateIP string `json:"private_ip_address"`
	SSHKeyID  string `json:"ssh_key_id"`
}

// UnmarshalJSON reads a server leniently: a field that is null or not a string (a numeric
// address, say) is "" instead of failing the whole cluster, so one odd server can be dropped
// (it has no usable address) without making every command on the cluster fail. A server is
// still being provisioned while its role and hostname are null.
func (s *Server) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var raw struct {
		Role      any `json:"role"`
		Hostname  any `json:"hostname"`
		Status    any `json:"status"`
		PublicIP  any `json:"public_ip_address"`
		PrivateIP any `json:"private_ip_address"`
		SSHKeyID  any `json:"ssh_key_id"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	str := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		return ""
	}
	*s = Server{Role: str(raw.Role), Hostname: str(raw.Hostname), Status: str(raw.Status),
		PublicIP: str(raw.PublicIP), PrivateIP: str(raw.PrivateIP), SSHKeyID: str(raw.SSHKeyID)}
	return nil
}

// NodePool is a group of a cluster's nodes.
type NodePool struct {
	Servers []Server `json:"servers"`
}

// Cluster is a cluster with its bastion and nodes (GET /clusters/{id}).
type Cluster struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Status    string     `json:"status"`
	Bastion   *Server    `json:"bastion_server"`
	NodePools []NodePool `json:"node_pools"`
}

// Nodes lists every node of every pool, in the API's order. It never returns nil.
func (c Cluster) Nodes() []Server {
	nodes := []Server{}
	for _, p := range c.NodePools {
		nodes = append(nodes, p.Servers...)
	}
	return nodes
}

// Address is where to reach the server: its private address if it has one, else its public
// one (as the bash script chose). It may be "" or "N/A": sshx.CheckAddr refuses those.
func (s Server) Address() string {
	if usable(s.PrivateIP) {
		return s.PrivateIP
	}
	return s.PublicIP
}

func usable(ip string) bool { return ip != "" && ip != "N/A" }

// Masters lists the control-plane nodes (role "master", any case), in the API's order.
func (c Cluster) Masters() []Server {
	var out []Server
	for _, n := range c.Nodes() {
		if strings.EqualFold(n.Role, "master") {
			out = append(out, n)
		}
	}
	return out
}

// Node finds a node by its exact hostname.
func (c Cluster) Node(hostname string) (Server, bool) {
	for _, n := range c.Nodes() {
		if n.Hostname == hostname {
			return n, true
		}
	}
	return Server{}, false
}

// Secret is a string that never prints itself: not with %v or %#v, not in JSON. Use string(s)
// where the value is really needed.
type Secret string

func (Secret) String() string               { return "[redacted]" }
func (Secret) GoString() string             { return "[redacted]" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// SSHKey is an SSH key pair of an org, with its private half (GET /ssh/{id}?reveal=true).
type SSHKey struct {
	ID         string `json:"id"`
	PrivateKey Secret `json:"private_key"`
}

// Text is a string field read leniently: null is "", and a value that is not a string (a number
// id, an error object) is its JSON text, so a run with an odd field is shown, not an error.
type Text string

// UnmarshalJSON implements json.Unmarshaler.
func (t *Text) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = Text(s)
		return nil
	}
	*t = Text(strings.TrimSpace(string(b)))
	return nil
}

// Action is something that can be run on a cluster (GET /admin/actions).
type Action struct {
	ID          Text `json:"id"`
	Label       Text `json:"label"`
	Description Text `json:"description"`
}

// Run is one run of an action on a cluster. A run in a list has only some of the fields.
type Run struct {
	ID         Text `json:"id"`
	Action     Text `json:"action"`
	Status     Text `json:"status"`
	Error      Text `json:"error"`
	Message    Text `json:"message"` // what the API says when a run was not created
	CreatedAt  Text `json:"created_at"`
	UpdatedAt  Text `json:"updated_at"`
	FinishedAt Text `json:"finished_at"`
}

// Active reports whether the run is still going (queued or running): it will change.
func (r Run) Active() bool {
	s := strings.ToLower(string(r.Status))
	return s == "queued" || s == "running"
}
