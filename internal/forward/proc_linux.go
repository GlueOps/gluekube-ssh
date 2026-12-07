//go:build linux

package forward

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// IsForward reports whether pid is an ssh process forwarding the local port to the API port.
// It is how a recorded pid is told from a different process that reused the number.
func IsForward(pid, port int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	return isForward(strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), port)
}

// listenInodes are the socket inodes listening on a TCP port, from /proc/net/tcp and tcp6.
func listenInodes(port int) map[string]bool {
	inodes := map[string]bool{}
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "0A" { // 0A is LISTEN
				continue
			}
			i := strings.LastIndex(fields[1], ":")
			if i < 0 {
				continue
			}
			if p, err := strconv.ParseInt(fields[1][i+1:], 16, 32); err == nil && int(p) == port {
				inodes[fields[9]] = true
			}
		}
	}
	return inodes
}

// Holders lists the processes of this user that listen on the port. Another user's processes
// are not visible, so an empty answer for a busy port means the holder is unknown.
func Holders(port int) []Holder {
	inodes := listenInodes(port)
	if len(inodes) == 0 {
		return nil
	}
	var out []Holder
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range procs {
		pid, err := strconv.Atoi(filepath.Base(p))
		if err != nil {
			continue
		}
		fds, err := os.ReadDir(p + "/fd")
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(p + "/fd/" + fd.Name())
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			if inodes[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] {
				comm, _ := os.ReadFile(p + "/comm")
				out = append(out, Holder{PID: pid, Comm: string(bytes.TrimSpace(comm))})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}
