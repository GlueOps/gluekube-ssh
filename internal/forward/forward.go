// Package forward keeps track of the detached port forwards gluekube-ssh starts, checks the local
// port a forward needs, and stops a forward only when the process is verifiably its own ssh.
package forward

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// RemotePort is the Kubernetes API port on the master a forward leads to.
const RemotePort = 6443

// Spec is the -L argument of a forward from the local port.
func Spec(local int) string { return fmt.Sprintf("%d:localhost:%d", local, RemotePort) }

// Entry is one detached forward.
type Entry struct {
	PID       int       `json:"pid"`
	LocalPort int       `json:"local_port"`
	Cluster   string    `json:"cluster"`
	Node      string    `json:"node"`
	Started   time.Time `json:"started"`
	Log       string    `json:"log"`
}

// Store is the directory the forwards file and the forwards' logs live in.
type Store struct{ Dir string }

// DefaultDir is $XDG_STATE_HOME/gluekube-ssh, or ~/.local/state/gluekube-ssh.
func DefaultDir() (string, error) {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "gluekube-ssh"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "gluekube-ssh"), nil
}

func (s Store) file() string { return filepath.Join(s.Dir, "forwards.json") }

// LogPath is where the forward on a local port writes ssh's output.
func (s Store) LogPath(port int) string {
	return filepath.Join(s.Dir, fmt.Sprintf("forward-%d.log", port))
}

// OpenLog creates the forward's log (mode 0600), replacing an old one.
func (s Store) OpenLog(port int) (*os.File, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", s.Dir, err)
	}
	return os.OpenFile(s.LogPath(port), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

// Load reads the recorded forwards; a missing file is none. The slice is never nil.
func (s Store) Load() ([]Entry, error) {
	b, err := os.ReadFile(s.file())
	if errors.Is(err, os.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.file(), err)
	}
	var f struct {
		Forwards []Entry `json:"forwards"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.file(), err)
	}
	if f.Forwards == nil {
		f.Forwards = []Entry{}
	}
	sort.Slice(f.Forwards, func(i, j int) bool { return f.Forwards[i].LocalPort < f.Forwards[j].LocalPort })
	return f.Forwards, nil
}

// Save writes the forwards atomically (mode 0600).
func (s Store) Save(entries []Entry) error {
	if entries == nil {
		entries = []Entry{}
	}
	b, err := json.MarshalIndent(map[string]any{"forwards": entries}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", s.Dir, err)
	}
	tmp, err := os.CreateTemp(s.Dir, ".forwards-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.file())
}

// Add records e, replacing an entry for the same local port.
func (s Store) Add(e Entry) error {
	all, err := s.Load()
	if err != nil {
		return err
	}
	kept := all[:0]
	for _, o := range all {
		if o.LocalPort != e.LocalPort {
			kept = append(kept, o)
		}
	}
	return s.Save(append(kept, e))
}

// ErrBusy means something already listens on the local port.
var ErrBusy = errors.New("port is in use")

// CheckPort reports nil when a forward can listen on port (localhost, v4 and v6), ErrBusy when
// something already does, and another error when it cannot be told (a privileged port).
func CheckPort(port int) error {
	for _, addr := range []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("[::1]:%d", port)} {
		ln, err := net.Listen("tcp", addr)
		switch {
		case err == nil:
			ln.Close()
		case errors.Is(err, syscall.EADDRINUSE):
			return ErrBusy
		case errors.Is(err, syscall.EADDRNOTAVAIL), errors.Is(err, syscall.EAFNOSUPPORT):
			// no IPv6 here: nothing to check on that address
		default:
			return fmt.Errorf("check port %d: %w", port, err)
		}
	}
	return nil
}

// Holder is a process that listens on a port.
type Holder struct {
	PID  int    `json:"pid"`
	Comm string `json:"comm"`
}

// Alive reports whether a process with this pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Stop ends the process: SIGTERM, then SIGKILL if it is still there after wait. It never
// escalates privileges: a process of another user fails with an error.
func Stop(pid int, wait time.Duration) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return fmt.Errorf("stop pid %d: %w", pid, err)
	}
	if waitGone(pid, wait) {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill pid %d: %w", pid, err)
	}
	if waitGone(pid, 2*time.Second) {
		return nil
	}
	return fmt.Errorf("pid %d is still running", pid)
}

func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !Alive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// isForward reports whether a command line is `ssh ... -L <port>:localhost:6443 ...`.
func isForward(argv []string, port int) bool {
	if len(argv) == 0 || filepath.Base(argv[0]) != "ssh" {
		return false
	}
	spec := Spec(port)
	for i, a := range argv {
		if a == "-L" && i+1 < len(argv) && argv[i+1] == spec {
			return true
		}
	}
	return false
}
