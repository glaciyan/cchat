import sys, time
from drive import Session
base, timeout, idle = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
s = Session(f"{base}/idle-{timeout}", wait_timeout=timeout, env={"CCHAT_WORDING": "new"}); s.pump(6)
s.prompt("Say hi."); s.until("stop", 1, 60); s.pump(idle)
n = s.count("stop"); t = time.time(); s.send("@heron: @otter are you there? Reply briefly.")
print(f"timeout={timeout}s idle={idle}s woke:", s.until("stop", n+1, 40), round(time.time()-t, 1), "s")
print([r["event"] for r in s.log()][-8:]); print("\n".join(s.text().splitlines()[-9:])); s.prompt("/exit"); s.pump(2)
