package kube

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const adminConf = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Q0FEQVRBMTIzNDU2Nzg5MA==
    server: https://10.0.0.3:6443
  name: kubernetes
contexts:
- context:
    cluster: kubernetes
    user: kubernetes-admin
  name: kubernetes-admin@kubernetes
current-context: kubernetes-admin@kubernetes
kind: Config
preferences: {}
users:
- name: kubernetes-admin
  user:
    client-certificate-data: Q0VSVA==
    client-key-data: S0VZREFUQQ==
`

func TestRewritePointsKubernetesAtTheForward(t *testing.T) {
	out, url, err := Rewrite([]byte(adminConf), 6443)
	if err != nil || url != "https://127.0.0.1:6443" {
		t.Fatalf("%v %q", err, url)
	}
	var got struct {
		Clusters []struct {
			Name    string
			Cluster struct {
				Server string
				CAData string `yaml:"certificate-authority-data"`
			}
		}
		Users []struct {
			User struct {
				Cert string `yaml:"client-certificate-data"`
				Key  string `yaml:"client-key-data"`
			}
		}
		CurrentContext string `yaml:"current-context"`
		Kind           string
	}
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("output is not YAML: %v\n%s", err, out)
	}
	if len(got.Clusters) != 1 || got.Clusters[0].Cluster.Server != "https://127.0.0.1:6443" ||
		got.Clusters[0].Cluster.CAData != "Q0FEQVRBMTIzNDU2Nzg5MA==" || got.Users[0].User.Cert != "Q0VSVA==" ||
		got.Users[0].User.Key != "S0VZREFUQQ==" || got.CurrentContext != "kubernetes-admin@kubernetes" || got.Kind != "Config" {
		t.Fatalf("%+v\n%s", got, out)
	}
	if strings.Contains(string(out), "10.0.0.3") {
		t.Fatalf("the old server is still in the file:\n%s", out)
	}
	out, url, err = Rewrite([]byte(adminConf), 16443)
	if err != nil || url != "https://127.0.0.1:16443" || !strings.Contains(string(out), "https://127.0.0.1:16443") {
		t.Fatalf("%v %q", err, url)
	}
}

// What an ssh banner, an error or an empty answer looks like is never written as a kubeconfig.
func TestRewriteRefusesWhatIsNotAKubeconfig(t *testing.T) {
	for name, in := range map[string]string{
		"empty":       "",
		"blank":       "  \n\n",
		"banner":      "Welcome to Debian!\nsudo: a password is required\n",
		"scalar":      "hello",
		"list":        "- a\n- b\n",
		"no kind":     strings.Replace(adminConf, "kind: Config\n", "", 1),
		"other kind":  strings.Replace(adminConf, "kind: Config", "kind: Pod", 1),
		"no cluster":  strings.Replace(adminConf, "name: kubernetes\ncontexts", "name: other\ncontexts", 1),
		"no server":   strings.Replace(adminConf, "    server: https://10.0.0.3:6443\n", "", 1),
		"broken yaml": "kind: Config\nclusters: [\n",
	} {
		if out, _, err := Rewrite([]byte(in), 6443); err == nil {
			t.Errorf("%s: accepted:\n%s", name, out)
		}
	}
}

func TestOursRecognisesOnlyAFileRewriteMade(t *testing.T) {
	out, _, err := Rewrite([]byte(adminConf), 6443)
	if err != nil {
		t.Fatal(err)
	}
	if !Ours(out) {
		t.Fatalf("not recognised:\n%s", out)
	}
	for name, in := range map[string]string{
		"the master's own admin.conf": adminConf,
		"empty":                       "",
		"garbage":                     "just some text",
		"someone's kubeconfig":        strings.Replace(string(out), "name: kubernetes\n", "name: prod-eks\n", 1),
		"remote server":               strings.Replace(string(out), "https://127.0.0.1:6443", "https://example.com:6443", 1),
		"look-alike host":             strings.Replace(string(out), "https://127.0.0.1:6443", "https://127.0.0.1.evil.example:6443", 1),
		"two clusters":                string(out) + "",
	} {
		if name == "two clusters" {
			in = strings.Replace(string(out), "contexts:", "- cluster:\n    server: https://127.0.0.1:1\n  name: second\ncontexts:", 1)
		}
		if Ours([]byte(in)) {
			t.Errorf("%s: wrongly recognised as ours", name)
		}
	}
}

func TestWriteAtomicIsPrivateAndKeepsTheOldFileOnFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".kube")
	path := filepath.Join(dir, "config")
	if err := WriteAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(path, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "two" {
		t.Fatalf("%q", b)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("not tightened: %v", st.Mode().Perm())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".kubeconfig-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// a path that cannot be written leaves the old content: path is a directory here
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(filepath.Join(dir, "sub"), []byte("x")); err == nil {
		t.Fatal("replaced a directory")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".kubeconfig-*")); len(left) != 0 {
		t.Fatalf("temp files left after a failure: %v", left)
	}
}

func TestBackupCopiesPrivatelyAndNeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	name, err := Backup(path, now)
	if err != nil || !strings.HasSuffix(name, "config.bak-20261207T103000Z") {
		t.Fatalf("%q %v", name, err)
	}
	if b, _ := os.ReadFile(name); string(b) != "mine" {
		t.Fatalf("%q", b)
	}
	if st, _ := os.Stat(name); st.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", st.Mode().Perm())
	}
	if _, err := Backup(path, now); err == nil {
		t.Fatal("a second backup in the same second overwrote the first")
	}
	if _, err := Backup(filepath.Join(t.TempDir(), "nope"), now); err == nil {
		t.Fatal("backed up a missing file")
	}
}
