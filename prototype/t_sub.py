import sys
from drive import Session
s = Session(sys.argv[1] + "/sub"); s.pump(7)
s.prompt("Use the Agent tool to start two general-purpose subagents in parallel. Tell each only this: 'Run the bash command `cchat whoami`, then report the cchat name you were told at the start and the command output.' Then run `cchat whoami` yourself and show all three results.")
def names(): return sum(r["event"]=="whoami" for r in s.log())
import time
end=time.time()+150
while time.time()<end and not (names()>=3 and s.count("substop")>=2): s.pump(1)
s.pump(15); print(s.text())
for r in s.log():
    if r["event"] in ("substart","substop","rewrote","whoami","stop"): print({k:v for k,v in r.items() if v and k not in("t","ppid","sid")})
s.prompt("/exit"); s.pump(2)
