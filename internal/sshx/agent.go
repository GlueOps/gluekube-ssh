package sshx

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// maxSockPath is a safe length for a unix socket path (the limit is 104 on macOS, 108 on Linux).
const maxSockPath = 100

// Agent is an ssh-agent that lives inside this process and listens on a private socket
// (a 0700 directory). It holds only the keys added to it, for as long as the command runs, so the
// user's own agent is neither read nor changed (the bash script ran `ssh-add -D`, which wiped it).
type Agent struct {
	dir, sock string
	ln        net.Listener
	keys      agent.Agent
	wg        sync.WaitGroup
	once      sync.Once
}

// StartAgent starts an agent in a new private directory under base. "" uses $XDG_RUNTIME_DIR, or
// /tmp: not os.TempDir, whose path can be too long for a unix socket.
func StartAgent(base string) (*Agent, error) {
	if base == "" {
		base = os.Getenv("XDG_RUNTIME_DIR")
		if st, err := os.Stat(base); err != nil || !st.IsDir() {
			base = "/tmp"
		}
	}
	dir, err := os.MkdirTemp(base, "gluekube-agent-")
	if err != nil {
		return nil, fmt.Errorf("create the key agent directory: %w", err)
	}
	sock := filepath.Join(dir, "a.sock")
	if len(sock) > maxSockPath {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("agent socket path %q is too long for a unix socket", sock)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("start the key agent: %w", err)
	}
	a := &Agent{dir: dir, sock: sock, ln: ln, keys: agent.NewKeyring()}
	a.wg.Add(1)
	go a.serve()
	return a, nil
}

func (a *Agent) serve() {
	defer a.wg.Done()
	for {
		conn, err := a.ln.Accept()
		if err != nil {
			return
		}
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			defer conn.Close()
			_ = agent.ServeAgent(a.keys, conn)
		}()
	}
}

// Socket is the path ssh finds the agent at.
func (a *Agent) Socket() string { return a.sock }

// AddKey adds a PEM private key. comment says where it came from (a key id); the key itself
// never appears in an error. A passphrase-protected key is refused: AutoGlue keys have none.
func (a *Agent) AddKey(comment, pem string) error {
	raw, err := ssh.ParseRawPrivateKey([]byte(pem))
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return errors.New("the private key is passphrase protected")
		}
		return fmt.Errorf("the private key cannot be read: %w", err)
	}
	if err := a.keys.Add(agent.AddedKey{PrivateKey: raw, Comment: comment}); err != nil {
		return fmt.Errorf("add the private key to the agent: %w", err)
	}
	return nil
}

// Close stops the agent, drops its keys and removes its directory. It is safe to call twice.
func (a *Agent) Close() error {
	var err error
	a.once.Do(func() {
		_ = a.ln.Close()
		a.wg.Wait()
		_ = a.keys.RemoveAll()
		err = os.RemoveAll(a.dir)
	})
	return err
}
