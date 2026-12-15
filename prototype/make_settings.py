import json, sys
from pathlib import Path
B = str(Path(__file__).resolve().parent / "bin/cchat")
def h(kind, **kw): return {"type": "command", "command": f"{B} hook {kind}", **kw}
def g(*hooks, **kw): return [{**kw, "hooks": list(hooks)}]
wait = h("wait", asyncRewake=True, timeout=int(sys.argv[1]) if len(sys.argv) > 1 else 86400)
json.dump({
  "permissions": {"allow": ["Bash(cchat *)"]},
  "hooks": {
    "SessionStart": g(h("start"), wait), "Stop": g(h("stop"), wait),
    "UserPromptSubmit": g(h("prompt")), "PostToolUse": g(h("post")),
    "PreToolUse": g(h("pre"), matcher="Bash"), "SubagentStart": g(h("substart")),
    "SubagentStop": g(h("substop")), "SessionEnd": g(h("end")),
  }}, sys.stdout, indent=1)
