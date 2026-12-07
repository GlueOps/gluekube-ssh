package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A file written by the bash script (and cde-init.sh) loads as it is.
func TestLoadReadsTheBashFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	bash := `{"profiles":[{"name":"prod","api_key":"k1","api_endpoint":"https://autoglue.glueopshosted.com/api/v1"},{"name":"nonprod","api_key":"k2","api_endpoint":"https://autoglue.glueopshosted.rocks/api/v1"}]}`
	if err := os.WriteFile(path, []byte(bash), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Store{path}.Load()
	if err != nil || len(f.Profiles) != 2 {
		t.Fatalf("%v %+v", err, f)
	}
	if p, ok := f.Find("nonprod"); !ok || p.APIKey != "k2" || p.APIEndpoint != NonprodEndpoint {
		t.Fatalf("%+v %v", p, ok)
	}
	if got := strings.Join(f.Names(), ","); got != "prod,nonprod" {
		t.Fatalf("names %q", got)
	}
}

func TestLoadMissingFileIsEmptyNotNil(t *testing.T) {
	f, err := Store{filepath.Join(t.TempDir(), "nope", "config.json")}.Load()
	if err != nil || f.Profiles == nil || len(f.Profiles) != 0 {
		t.Fatalf("%v %#v", err, f)
	}
}

func TestLoadRejectsBrokenJSONNamingTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{path}).Load(); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("err %v", err)
	}
}

// The file holds API keys: it is written 0600 in a 0700 directory, and a looser file is tightened.
func TestSaveIsPrivateAndTightensAnOpenFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "autoglue-ssh")
	path := filepath.Join(dir, "config.json")
	s := Store{path}
	if err := s.Save(File{Profiles: []Profile{{Name: "a", APIKey: "k", APIEndpoint: ProdEndpoint}}}); err != nil {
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
	if err := s.Save(File{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("not tightened: %v", st.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `"profiles": []`) {
		t.Fatalf("empty list must be [] not null: %s", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".config-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestAddRefusesADuplicateAndRemoveReports(t *testing.T) {
	var f File
	if err := f.Add(Profile{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Add(Profile{Name: "a"}); err == nil {
		t.Fatal("duplicate accepted")
	}
	if !f.Remove("a") || f.Remove("a") || len(f.Profiles) != 0 {
		t.Fatalf("%+v", f)
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"prod": true, "non-prod_1.x": true, "": false, "-x": false, "a b": false, "a/b": false, `a"b`: false,
	} {
		if got := ValidName(name); got != want {
			t.Errorf("ValidName(%q) = %v, want %v", name, got, want)
		}
	}
}
