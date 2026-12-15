"""End-to-end check with real interactive Claude sessions, the real plugin, server and helper.

    go build -o cchat . && uv run --no-project --with pyte python e2e/run.py <empty-dir> [model] [part,part]

Parts: restart, compact, handoff, resume, permission, hint. Default: all.
Uses your Claude login and tokens. cchat's own config and state go to <empty-dir>.
Transcripts stay in the Claude config dir; their ids are in <empty-dir>/sessions.txt.
"""
import fcntl, json, os, pty, re, select, signal, sqlite3, struct, subprocess, sys, termios, time, uuid
from pathlib import Path
import pyte

REPO = Path(__file__).resolve().parent.parent
BASE = Path(sys.argv[1]).resolve(); MODEL = sys.argv[2] if len(sys.argv) > 2 else "sonnet"
PARTS = sys.argv[3].split(",") if len(sys.argv) > 3 else ["restart", "compact", "handoff", "resume", "permission", "hint"]
PORT = 17420
(BASE / "config").mkdir(parents=True); (BASE / "state").mkdir()
(BASE / "token").write_text(uuid.uuid4().hex)
(BASE / "config/config.json").write_text(json.dumps({"server": f"http://127.0.0.1:{PORT}", "token": (BASE / "token").read_text(), "machine": "testdesk"}))
ENV = {k: v for k, v in os.environ.items() if not k.startswith("CLAUDE") or k == "CLAUDE_CONFIG_DIR"}
ENV.update(CCHAT_CONFIG_DIR=str(BASE / "config"), CCHAT_STATE_DIR=str(BASE / "state"), PATH=f"{REPO}:{ENV['PATH']}", TERM="xterm-256color")
results = []

def check(what, ok, detail=""):
    results.append(bool(ok)); print(("PASS  " if ok else "FAIL  ") + what + (f"  ({detail})" if detail else ""), flush=True)

def start_server():
    p = subprocess.Popen([REPO / "cchat", "serve", "--addr", f"127.0.0.1:{PORT}", "--db", BASE / "db", "--token-file", BASE / "token"], stderr=open(BASE / "server.log", "a"))
    time.sleep(0.5); return p

def q(sql, *a):
    db = sqlite3.connect(f"file:{BASE/'db'}?mode=ro", uri=True, timeout=5)
    try: return db.execute(sql, a).fetchall()
    finally: db.close()

def cli(*a): return subprocess.run([REPO / "cchat", *a], env=ENV, cwd=REPO, capture_output=True, text=True)

class Session:
    all = []
    def __init__(self, resume=None, mode=None):
        self.sid = resume or str(uuid.uuid4())
        if not resume:
            with open(BASE / "sessions.txt", "a") as f: f.write(self.sid + "\n")
        self.screen = pyte.Screen(130, 45); self.stream = pyte.ByteStream(self.screen)
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.chdir(REPO)
            os.execvpe("claude", ["claude", "--setting-sources", "", "--strict-mcp-config", "--plugin-dir", str(REPO / "plugin"), "--model", MODEL,
                "--settings", json.dumps({"permissions": {"allow": ["Bash(cchat *)"]}}), *(["--permission-mode", mode] if mode else []),
                *(["--resume", self.sid] if resume else ["--session-id", self.sid])], ENV)
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", 45, 130, 0, 0))
        Session.all.append(self); pump(8)
    def text(self): return "\n".join(l.rstrip() for l in self.screen.display if l.strip())
    def key(self, s): os.write(self.fd, s.encode()); pump(0.7)
    def prompt(self, s): self.key(s); self.key("\r")
    def state(self): r = q("SELECT state FROM agents WHERE session=? AND agent_id=''", self.sid); return r[0][0] if r else None
    def name(self): r = q("SELECT name FROM agents WHERE session=? AND agent_id=''", self.sid); return r[0][0] if r else None
    def exit(self): self.prompt("/exit"); pump(3)

def pump(secs):
    end = time.time() + secs
    while time.time() < end:
        for s in select.select([s.fd for s in Session.all], [], [], 0.1)[0]:
            o = next(x for x in Session.all if x.fd == s)
            try: o.stream.feed(os.read(s, 65536))
            except OSError: Session.all.remove(o)

def until(f, timeout=120):
    t = time.time()
    while time.time() - t < timeout:
        if f(): return round(time.time() - t, 1) or 0.1
        pump(0.4)
    return None

def wait_idle(*ss): return until(lambda: all(s.state() == "idle" for s in ss))
def msgs(kind): return q("SELECT m.id, a.name, m.body, coalesce(m.reply_to,0) FROM messages m JOIN agents a ON a.id=m.author WHERE type=? ORDER BY m.id", kind)

server = start_server()
try:
    a = Session(); b = Session()
    a.prompt("Join the cchat work item `general`, claim it and set a status saying you are testing. Then finish your turn."); 
    b.prompt("Join the cchat work item `general`. Then finish your turn.")
    check("two sessions join and become wakeable", wait_idle(a, b), f"{a.name()}, {b.name()}")
    check("claim and status recorded", q("SELECT 1 FROM threads WHERE claim IS NOT NULL") and q("SELECT 1 FROM statuses"))
    A, B = a.name(), b.name()

    a.prompt(f"Ask @{B} on cchat which syscall runHelper in internal/cli/config.go uses to keep a second helper from running. Don't look it up yourself and don't use --wait. Finish your turn after asking.")
    t = until(lambda: any(m[1] == B for m in msgs("reply")))
    check("idle session wakes and answers a question", t, f"{t}s")
    check("answer wakes the asker", until(lambda: re.search("flock", a.text(), re.I)) and wait_idle(a, b))
    n = len(msgs("reply")) + len(msgs("note")); pump(12)
    check("conversation ends by itself", n == len(msgs("reply")) + len(msgs("note")) and wait_idle(a, b), f"{n} replies/notes")

    if "restart" in PARTS:
        os.kill(json.loads(cli("helper", "info").stdout)["pid"], signal.SIGTERM); pump(1)
        server.terminate(); server.wait(); server = start_server()
        ok = until(lambda: len(json.loads(cli("helper", "info").stdout or "{}").get("sessions", [])) == 2 and wait_idle(a, b), 40)
        pump(5)
        n = len(msgs("reply")); a.prompt(f"Ask @{B} on cchat what the default Go module name in go.mod is, then finish your turn.")
        t = until(lambda: len(msgs("reply")) > n)
        check("still wakes after helper and server restart", ok and t, f"{t}s"); wait_idle(a, b)

    if "compact" in PARTS:
        b.prompt("/compact"); until(lambda: "ompacted" in b.text(), 90); pump(6)
        check("compacted session is wakeable", b.state() == "idle", b.state())
        n = len(msgs("reply")); a.prompt(f"Ask @{B} on cchat which port e2e/run.py uses, then finish your turn.")
        t = until(lambda: len(msgs("reply")) > n); check("compacted session answers", t, f"{t}s"); wait_idle(a, b)

    if "handoff" in PARTS:
        a.prompt(f"Hand your cchat work item off to @{B}. What remains: count the test functions in internal/cli/cli_test.go and post the number as a note on the work item. Then finish your turn.")
        t = until(lambda: q("SELECT 1 FROM threads t JOIN agents x ON x.id=t.claim WHERE x.name=?", B))
        check("handoff is accepted by the other session", t and msgs("handoff"), f"{t}s")
        check("the recipient does the remaining work", until(lambda: any(m[1] == B and "7" in m[2] for m in msgs("note"))))
        check("handoff has code state", msgs("handoff") and "branch build-cchat" in msgs("handoff")[-1][2]); wait_idle(a, b)

    if "resume" in PARTS:
        b.exit(); check("closed session is reported closed", until(lambda: b.state() == "closed", 20))
        a.prompt(f"Ask @{B} on cchat what the name of the Go helper package is, then finish your turn and tell me what cchat said about delivery.")
        wait_idle(a); n = len(msgs("reply"))
        b2 = Session(resume=b.sid)
        t = until(lambda: len(msgs("reply")) > n, 60) 
        check("resumed session answers stored mail unprompted", t, f"{t}s, state {b2.state()}, same name {b2.name() == B}"); 
        if not t: print(b2.text())
        wait_idle(a, b2)

    if "permission" in PARTS:
        c = Session(mode="manual")
        c.prompt("Join the cchat work item `general`. After that run the bash command `touch /tmp/cchat-e2e-never && echo done` and then finish.")
        until(lambda: re.search(r"Do you want to", c.text()), 90); C = c.name()
        a.prompt(f"Ask @{C} on cchat what 6 times 7 is, then finish your turn."); wait_idle(a); pump(3)
        n = len(msgs("reply")); blocked = re.search(r"Do you want to", c.text())
        c.key("\x1b"); pump(3); c.prompt("Go on without that command.")
        t = until(lambda: any(m[1] == C for m in msgs("reply")))
        check("mail waits behind a permission prompt", blocked and t, f"{t}s"); wait_idle(a)
        c.exit()

    if "hint" in PARTS:
        d = Session(); d.prompt("Without running any tools: quote the text about cchat you were given at the start of this session, if any.")
        check("unjoined session gets only the hint", until(lambda: "cchat join" in d.text(), 60) and d.name() is None)
        if d.name() or "cchat join" not in d.text(): print(d.text())
        d.exit()
    for s in list(Session.all): s.exit()
    check("no waiter left", not [l for l in subprocess.run(["pgrep", "-af", "cchat hook wait"], capture_output=True, text=True).stdout.splitlines() if "pgrep" not in l])
finally:
    for s in Session.all: 
        try: os.kill(s.pid, signal.SIGKILL)
        except ProcessLookupError: pass
    out = cli("helper", "info").stdout
    if out: os.kill(json.loads(out)["pid"], signal.SIGTERM)
    server.terminate()
print(f"{sum(results)}/{len(results)} passed")
for m in q("SELECT m.id, a.name, m.type, substr(m.body,1,160) FROM messages m JOIN agents a ON a.id=m.author ORDER BY m.id"): print("  ", m)
sys.exit(not all(results))
