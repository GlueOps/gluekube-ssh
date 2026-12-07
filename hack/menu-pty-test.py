#!/usr/bin/env python3
"""Drives the interactive menu of a built gluekube-ssh through a pseudo-terminal.

The unit tests script the menu's prompter, so they never touch the real terminal layer (huh): arrow
keys, Enter, Esc as "back", Ctrl-C, the hidden API key, the "press Enter" hold. This does, against a
mock AutoGlue API on loopback. Nothing leaves this machine and no real HOME is touched.

    CGO_ENABLED=0 go build -o bin/gluekube-ssh . && python3 hack/menu-pty-test.py [bin/gluekube-ssh]

A terminal emulator answers two queries and reports a size; this does the same, or the menu draws nothing.
"""
import fcntl, json, os, pty, re, select, signal, struct, subprocess, sys, tempfile, termios, time
from http.server import BaseHTTPRequestHandler, HTTPServer

CLUSTER = {
    "id": "c1", "name": "nonprod.acme.example", "status": "ready",
    "bastion_server": {"hostname": "bastion", "public_ip_address": "203.0.113.10", "ssh_key_id": "kb"},
    "node_pools": [{"servers": [{"role": "master", "hostname": "m1", "private_ip_address": "10.0.0.3", "ssh_key_id": "kn"}]}],
}


class Mock(BaseHTTPRequestHandler):
    def do_GET(self):
        body = {"/me": {"id": "u1"}, "/orgs": [{"id": "o1", "name": "acme.example"}],
                "/clusters": [{"id": "c1", "name": "nonprod.acme.example"}], "/clusters/c1": CLUSTER}.get(self.path.split("?")[0])
        self.send_response(200 if body is not None else 404)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(body if body is not None else {"message": "not here"}).encode())

    def log_message(self, *a):
        pass


if len(sys.argv) > 1 and sys.argv[1] == "--mock":
    srv = HTTPServer(("127.0.0.1", 0), Mock)
    print(srv.server_address[1], flush=True)
    srv.serve_forever()

BIN = os.path.abspath(sys.argv[1] if len(sys.argv) > 1 else "bin/gluekube-ssh")
ANSI = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][A-Z0-9]")
ENTER, ESC, DOWN, CTRL_C = "\r", "\x1b", "\x1b[B", "\x03"


class Session:
    def __init__(self, home, args):
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 100, 0, 0))
            os.execve(BIN, [BIN] + args, dict(os.environ, HOME=home, TERM="xterm-256color", NO_COLOR="1"))
        self.buf = ""

    def _read(self, timeout):
        r, _, _ = select.select([self.fd], [], [], timeout)
        if not r:
            return True
        try:
            d = os.read(self.fd, 65536)
        except OSError:
            return False
        if not d:
            return False
        if b"\x1b]11;?" in d:  # what colour is the background?
            os.write(self.fd, b"\x1b]11;rgb:0000/0000/0000\x1b\\")
        if b"\x1b[6n" in d:  # where is the cursor?
            os.write(self.fd, b"\x1b[1;1R")
        self.buf += d.decode("utf-8", "replace")
        return True

    def expect(self, text, timeout=15):
        end = time.time() + timeout
        while time.time() < end:
            if text in ANSI.sub("", self.buf):
                return True
            if not self._read(0.2):
                return text in ANSI.sub("", self.buf)
        return False

    def send(self, keys):
        # Pause before the key, as a person would, but keep answering the terminal queries of the form
        # that has just started: a reply that arrives after the key would run into it (an Esc then
        # looks like the start of the reply), which a real terminal, answering at once, never does.
        end = time.time() + 0.3
        while time.time() < end:
            self._read(0.02)
        self.buf = ""
        os.write(self.fd, keys.encode())

    def state(self):
        """What the program is doing when it does not exit: in a form (raw terminal) or not."""
        try:
            lflag = termios.tcgetattr(self.fd)[3]
            mode = "raw (in a form)" if not lflag & termios.ICANON else "cooked (between forms)"
            with open("/proc/%d/wchan" % self.pid) as f:
                wchan = f.read()
            with open("/proc/%d/stat" % self.pid) as f:
                st = f.read().split()[2]
            return "terminal %s, process state %s, waiting in %s" % (mode, st, wchan)
        except Exception as e:  # pragma: no cover
            return "state unknown: %s" % e

    def finish(self, timeout=10):
        end = time.time() + timeout
        while time.time() < end:
            self._read(0.2)
            pid, status = os.waitpid(self.pid, os.WNOHANG)
            if pid:
                return os.waitstatus_to_exitcode(status)
        self.stuck = self.state()
        os.kill(self.pid, signal.SIGKILL)
        os.waitpid(self.pid, 0)
        return None


def scenario(home, args, steps):
    """steps: (text to wait for, keys to send). Returns (exit code, problems, everything seen)."""
    s, problems, seen = Session(home, args), [], ""
    for want, keys in steps:
        if not s.expect(want):
            problems.append("never saw %r; on screen: %r" % (want, ANSI.sub("", s.buf)[-300:]))
            break
        seen += ANSI.sub("", s.buf)
        if keys:  # a step with no keys just waits for the next screen: nothing to clear
            s.send(keys)
    code = s.finish()
    seen += ANSI.sub("", s.buf)
    if code is None:
        problems.append("did not exit; on screen: %r; %s" % (ANSI.sub("", s.buf)[-400:], getattr(s, "stuck", "")))
    return code, problems, seen


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    mock = subprocess.Popen([sys.executable, os.path.abspath(__file__), "--mock"], stdout=subprocess.PIPE, text=True)
    port = mock.stdout.readline().strip()
    failed = []
    try:
        with tempfile.TemporaryDirectory(prefix="gk-pty-") as home:
            cfg = os.path.join(home, ".config", "autoglue-ssh", "config.json")
            os.makedirs(os.path.dirname(cfg))
            with open(cfg, "w") as f:
                json.dump({"profiles": [{"name": "dev", "api_key": "KEY-123", "api_endpoint": "http://127.0.0.1:" + port}]}, f)

            def check(name, ok, detail=""):
                print(("PASS " if ok else "FAIL ") + name + ("" if ok else "  " + str(detail)))
                if not ok:
                    failed.append(name)

            code, problems, _ = scenario(home, ["menu", "--profile", "dev"], [
                ("Select organization:", ENTER), ("Select cluster:", ENTER),
                ("Cluster: nonprod.acme.example", ESC),  # Esc is back, not an error
                ("Select cluster:", ESC), ("Select organization:", ESC)])
            check("organization > cluster > menu, Esc goes back and out (exit 0)", code == 0 and not problems, (code, problems))

            code, problems, seen = scenario(home, ["menu", "--profile", "dev"], [
                ("Select organization:", ENTER), ("Select cluster:", ENTER),
                ("Cluster: nonprod.acme.example", DOWN * 5 + ENTER),  # Cluster Actions
                ("Cluster Actions - What would you like to do?", ENTER),  # Trigger: the mock has no actions
                ("Press Enter to continue", ENTER),  # an error is held on screen until Enter
                ("Cluster Actions - What would you like to do?", ESC), ("Cluster: nonprod.acme.example", ESC),
                ("Select cluster:", ESC), ("Select organization:", ESC)])
            check("arrow keys, an error held until Enter", code == 0 and not problems and "Failed to fetch actions" in seen, (code, problems))

            # Every form is its own terminal-UI program. Their leftovers used to swallow about 1 key in 12 from
            # the third form on (see TTY.input); 16 forms in one session make that very likely to show.
            steps = [("Select organization:", ENTER)]
            for _ in range(6):
                steps += [("Select cluster:", ENTER), ("Cluster: nonprod.acme.example", ESC)]
            steps += [("Select cluster:", ESC), ("Select organization:", ESC)]
            code, problems, _ = scenario(home, ["menu", "--profile", "dev"], steps)
            check("16 forms in one session: no key is lost", code == 0 and not problems, (code, problems))

            code, problems, _ = scenario(home, ["menu"], [("AutoGlue SSH - Profile Manager", DOWN * 3 + ENTER)])
            check("profile manager: Quit", code == 0 and not problems, (code, problems))
            code, problems, _ = scenario(home, ["menu"], [("AutoGlue SSH - Profile Manager", CTRL_C)])
            check("profile manager: Ctrl-C leaves", code == 0 and not problems, (code, problems))

            code, problems, seen = scenario(home, ["menu"], [
                ("AutoGlue SSH - Profile Manager", DOWN + ENTER),  # Add New Profile
                ("Profile name", "second" + ENTER), ("API Key", "KEY-456" + ENTER),
                ("Select API endpoint:", DOWN * 2 + ENTER),  # Custom
                ("API Endpoint URL", "http://127.0.0.1:%s" % port + ENTER),
                ("saved", ""), ("AutoGlue SSH - Profile Manager", ESC)])
            with open(cfg) as f:
                saved = json.load(f)
            names = [p["name"] for p in saved["profiles"]]
            mode = oct(os.stat(cfg).st_mode & 0o777)
            check("add a profile in the form: key hidden, validated, saved 0600",
                  "second" in names and "KEY-456" not in seen and mode == "0o600" and not problems, (names, mode, problems, "key echoed" if "KEY-456" in seen else ""))
    finally:
        mock.kill()
    if failed:
        sys.exit("FAILED: " + "; ".join(failed))
    print("ALL PASS")


main()
