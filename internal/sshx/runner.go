package sshx

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"
)

// Cmd is one ssh invocation.
type Cmd struct {
	Args           []string
	Env            []string  // nil: this process's environment
	Stdin          io.Reader // pass os.Stdin itself (an *os.File) so ssh gets the terminal
	Stdout, Stderr io.Writer
}

// Proc is an ssh started detached from this process.
type Proc struct {
	PID  int
	Done <-chan int // receives ssh's exit code once, if this process is still around to see it
}

// Runner runs ssh. Tests replace it to check the argv and to stand in for the cluster.
type Runner interface {
	// Run runs ssh and waits. The exit code is ssh's (128+N if a signal ended it); err is for
	// ssh not starting. A cancelled ctx sends SIGTERM.
	Run(ctx context.Context, c Cmd) (code int, err error)
	// Start runs ssh in a session of its own that outlives this process (a detached forward).
	Start(c Cmd) (Proc, error)
}

// ExecRunner runs the real ssh.
type ExecRunner struct {
	Binary string // "" is "ssh"
}

func (r ExecRunner) binary() string {
	if r.Binary == "" {
		return "ssh"
	}
	return r.Binary
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return -1
	}
	if code := ee.ExitCode(); code >= 0 {
		return code
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return -1
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, c Cmd) (int, error) {
	cmd := exec.CommandContext(ctx, r.binary(), c.Args...)
	cmd.Env = c.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	// SIGTERM, not the default SIGKILL: ssh then closes its forwards and its bastion hop cleanly
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if code := exitCode(err); code >= 0 {
		return code, nil
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return 128 + int(syscall.SIGTERM), nil
	}
	return -1, err
}

// Start implements Runner.
func (r ExecRunner) Start(c Cmd) (Proc, error) {
	cmd := exec.Command(r.binary(), c.Args...)
	cmd.Env = c.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, c.Stdout, c.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return Proc{}, err
	}
	done := make(chan int, 1)
	go func() {
		code := 0
		if err := cmd.Wait(); err != nil {
			if code = exitCode(err); code < 0 {
				code = 1
			}
		}
		done <- code
	}()
	return Proc{PID: cmd.Process.Pid, Done: done}, nil
}
