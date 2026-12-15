"""Drives a real interactive `claude` in a pty and reads its screen."""
import fcntl, json, os, pty, select, signal, struct, subprocess, termios, time, uuid
from pathlib import Path
import pyte
HERE = Path(__file__).resolve().parent
BIN = HERE / "bin/cchat"

class Session:
    def __init__(self, state, wait_timeout=86400, model="haiku", env=None):
        self.state = Path(state); self.state.mkdir(parents=True, exist_ok=True)
        self.sid = str(uuid.uuid4())
        with open(self.state / "sessions.txt", "a") as f: f.write(self.sid + "\n")
        s = self.state / f"settings-{self.sid[:8]}.json"
        s.write_text(subprocess.check_output(["python3", HERE / "make_settings.py", str(wait_timeout)], text=True))
        e = {k: v for k, v in os.environ.items() if not k.startswith("CLAUDE") or k == "CLAUDE_CONFIG_DIR"}
        e.update(CCHAT_PROTO_STATE=str(self.state), TERM="xterm-256color", **(env or {}))
        self.env = e
        self.screen = pyte.Screen(130, 45); self.stream = pyte.ByteStream(self.screen)
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.chdir(HERE.parent)
            os.execvpe("claude", ["claude", "--setting-sources", "", "--settings", str(s), "--strict-mcp-config",
                                  "--model", model, "--session-id", self.sid], e)
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", 45, 130, 0, 0))
    def pump(self, secs):
        end = time.time() + secs
        while time.time() < end:
            if select.select([self.fd], [], [], 0.1)[0]:
                try: self.stream.feed(os.read(self.fd, 65536))
                except OSError: return
    def text(self): return "\n".join(l.rstrip() for l in self.screen.display if l.strip())
    def type(self, s): os.write(self.fd, s.encode()); self.pump(0.6)
    def prompt(self, s): self.type(s); self.type("\r")
    def log(self):
        p = self.state / "log.jsonl"
        rows = [json.loads(l) for l in p.read_text().splitlines()] if p.exists() else []
        return rows
    def count(self, ev): return sum(r["event"] == ev for r in self.log())
    def until(self, ev, n, timeout=90):
        end = time.time() + timeout
        while time.time() < end:
            if self.count(ev) >= n: self.pump(0.5); return True
            self.pump(0.3)
        return False
    def send(self, msg): subprocess.run([BIN, "send", self.sid, msg], env=self.env, check=True)
    def waiters(self):
        out = subprocess.run(["pgrep", "-af", "cchat hook wait"], capture_output=True, text=True).stdout
        return [l for l in out.splitlines() if "pgrep" not in l]
    def kill(self, sig=signal.SIGKILL):
        os.kill(self.pid, sig)
