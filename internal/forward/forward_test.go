package forward

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreRoundTripPrivateAndReplacesAPort(t *testing.T) {
	s := Store{Dir: filepath.Join(t.TempDir(), "state")}
	if es, err := s.Load(); err != nil || es == nil || len(es) != 0 {
		t.Fatalf("%#v %v", es, err)
	}
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for _, e := range []Entry{{PID: 10, LocalPort: 7000, Cluster: "a", Started: now}, {PID: 11, LocalPort: 6443, Cluster: "b", Started: now}, {PID: 12, LocalPort: 7000, Cluster: "c", Started: now}} {
		if err := s.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	es, err := s.Load()
	if err != nil || len(es) != 2 || es[0].LocalPort != 6443 || es[1].PID != 12 || es[1].Cluster != "c" || !es[1].Started.Equal(now) {
		t.Fatalf("%+v %v", es, err)
	}
	if st, _ := os.Stat(filepath.Join(s.Dir, "forwards.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if err := s.Save(nil); err != nil {
		t.Fatal(err)
	}
	if es, _ := s.Load(); len(es) != 0 {
		t.Fatalf("%+v", es)
	}
	f, err := s.OpenLog(7000)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if st, _ := os.Stat(s.LogPath(7000)); st.Mode().Perm() != 0o600 {
		t.Fatalf("log mode %v", st.Mode().Perm())
	}
}

func TestLoadRejectsBrokenFile(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(s.Dir, "forwards.json"), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil {
		t.Fatal("accepted")
	}
}

func TestCheckPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := CheckPort(port); err != ErrBusy {
		t.Fatalf("busy port: %v", err)
	}
	ln.Close()
	if err := CheckPort(port); err != nil {
		t.Fatalf("free port: %v", err)
	}
}

// A listener bound only to ::1 is busy too: ssh -L localhost:... binds both.
func TestCheckPortSeesAnIPv6Listener(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	defer ln.Close()
	if err := CheckPort(ln.Addr().(*net.TCPAddr).Port); err != ErrBusy {
		t.Fatalf("%v", err)
	}
}

func TestIsForwardCommandLines(t *testing.T) {
	ssh := []string{"ssh", "-o", "BatchMode=yes", "-N", "-L", "6443:localhost:6443", "cluster@10.0.0.3"}
	for name, tc := range map[string]struct {
		argv []string
		port int
		want bool
	}{
		"our forward":           {ssh, 6443, true},
		"full path":             {append([]string{"/usr/bin/ssh"}, ssh[1:]...), 6443, true},
		"other local port":      {ssh, 7000, false},
		"not ssh":               {append([]string{"sleep"}, ssh[1:]...), 6443, false},
		"ssh without a forward": {[]string{"ssh", "cluster@10.0.0.3"}, 6443, false},
		"-L as a last word":     {[]string{"ssh", "-L"}, 6443, false},
		"empty":                 {nil, 6443, false},
		"look-alike spec":       {[]string{"ssh", "-L", "16443:localhost:6443"}, 6443, false},
	} {
		if got := isForward(tc.argv, tc.port); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	// this test process is not a forward
	if IsForward(os.Getpid(), 6443) {
		t.Error("the test binary was taken for a forward")
	}
}

func TestHoldersFindsTheListeningProcess(t *testing.T) {
	if _, err := os.Stat("/proc/net/tcp"); err != nil {
		t.Skip("no /proc")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hs := Holders(ln.Addr().(*net.TCPAddr).Port)
	found := false
	for _, h := range hs {
		if h.PID == os.Getpid() && h.Comm != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("this process is not among %+v", hs)
	}
	if hs := Holders(1); len(hs) != 0 {
		t.Fatalf("%+v", hs)
	}
}

func TestStopEndsAProcessAndIgnoresAGoneOne(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	if !Alive(cmd.Process.Pid) {
		t.Fatal("not alive")
	}
	if err := Stop(cmd.Process.Pid, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	<-reaped
	if Alive(cmd.Process.Pid) {
		t.Fatal("still alive")
	}
	if err := Stop(cmd.Process.Pid, time.Second); err != nil {
		t.Fatalf("a gone process is not an error: %v", err)
	}
	if Alive(0) || Alive(-1) {
		t.Fatal("pid 0 or -1 is not a process")
	}
}

// A process that ignores SIGTERM is killed after the wait.
func TestStopEscalatesToKill(t *testing.T) {
	cmd := exec.Command("sh", "-c", "trap '' TERM; while true; do sleep 1; done")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	time.Sleep(200 * time.Millisecond) // let the trap be installed
	start := time.Now()
	if err := Stop(cmd.Process.Pid, 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	<-reaped
	if time.Since(start) < 300*time.Millisecond {
		t.Fatal("killed before the wait was over")
	}
}
