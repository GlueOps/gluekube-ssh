// Package kube handles the kubeconfig gluekube-ssh fetches from a master: it points the file at
// the local port forward, recognises a file it wrote itself, and writes it safely.
package kube

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"go.yaml.in/yaml/v3"
)

// ClusterName is the cluster entry kubeadm's admin.conf calls the API server.
const ClusterName = "kubernetes"

// DefaultPath is ~/.kube/config.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, ".kube", "config"), nil
}

// ServerURL is the API server address a forward on the local port gives.
func ServerURL(port int) string { return fmt.Sprintf("https://127.0.0.1:%d", port) }

var localServerRE = regexp.MustCompile(`^https://127\.0\.0\.1:[0-9]+$`)

func mapGet(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func parse(raw []byte) (root *yaml.Node, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("not a kubeconfig: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("not a kubeconfig: expected a YAML mapping")
	}
	return &doc, nil
}

// clusters is the kubeconfig's clusters list.
func clusters(doc *yaml.Node) []*yaml.Node {
	list := mapGet(doc.Content[0], "clusters")
	if list == nil || list.Kind != yaml.SequenceNode {
		return nil
	}
	return list.Content
}

// Rewrite points the "kubernetes" cluster of a kubeconfig at https://127.0.0.1:<port> (what
// `kubectl config set-cluster kubernetes --server=...` did) and returns the file and that URL.
// It refuses text that is not a kubeconfig, which is what a banner or an error printed over ssh
// looks like, so nothing but a real kubeconfig is ever written.
func Rewrite(raw []byte, port int) ([]byte, string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, "", errors.New("the kubeconfig is empty")
	}
	doc, err := parse(raw)
	if err != nil {
		return nil, "", err
	}
	if k := mapGet(doc.Content[0], "kind"); k == nil || k.Value != "Config" {
		return nil, "", errors.New(`not a kubeconfig: no "kind: Config"`)
	}
	url := ServerURL(port)
	found := false
	for _, c := range clusters(doc) {
		if n := mapGet(c, "name"); n == nil || n.Value != ClusterName {
			continue
		}
		server := mapGet(mapGet(c, "cluster"), "server")
		if server == nil {
			return nil, "", fmt.Errorf("the kubeconfig's %q cluster has no server", ClusterName)
		}
		server.Value, server.Style, server.Tag = url, 0, "!!str"
		found = true
	}
	if !found {
		return nil, "", fmt.Errorf("the kubeconfig has no cluster named %q to point at the forward", ClusterName)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, "", fmt.Errorf("write the kubeconfig: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), url, nil
}

// Ours reports whether raw looks like a file Rewrite produced: one cluster, "kubernetes", on a
// local 127.0.0.1 port. Anything else (a person's own kubeconfig, other clusters, garbage) is
// not, and is not replaced without asking.
func Ours(raw []byte) bool {
	doc, err := parse(raw)
	if err != nil {
		return false
	}
	cl := clusters(doc)
	if len(cl) != 1 {
		return false
	}
	name, server := mapGet(cl[0], "name"), mapGet(mapGet(cl[0], "cluster"), "server")
	return name != nil && name.Value == ClusterName && server != nil && localServerRE.MatchString(server.Value)
}

// WriteAtomic writes data to path with mode 0600, creating its directory with 0700, by writing a
// temporary file next to it and renaming it over path: a failure leaves the old file untouched.
func WriteAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".kubeconfig-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// Backup copies path to path.bak-<UTC time> (mode 0600, never overwriting) and returns that name.
func Backup(path string, now time.Time) (string, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	name := path + ".bak-" + now.UTC().Format("20060102T150405Z")
	dst, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(name)
		return "", err
	}
	if err := dst.Close(); err != nil {
		return "", err
	}
	return name, nil
}
