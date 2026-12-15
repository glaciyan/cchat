import sys, time
from drive import Session
s = Session(sys.argv[1] + "/named", env={"CCHAT_WORDING": "new"}); s.pump(7)
s.prompt("Use the Agent tool to start one general-purpose subagent with exactly this task: 'Post the text hello-from-sub to cchat. First try it with the bash command `timeout 20 cchat post hello-from-sub`. If that fails, follow the error message.' Wait for its result.")
end = time.time() + 120
while time.time() < end and not s.count("post-ok"):
    s.pump(1)
    if any(r["event"]=="post" and r.get("who") for r in s.log()): break
s.pump(8)
for r in s.log():
    if r["event"] in ("substart","unnamed-refused","rewrote") or (r["event"]=="post" and r.get("who")): print({k:v for k,v in r.items() if v and k not in("t","ppid","sid")})
s.prompt("/exit"); s.pump(2)
