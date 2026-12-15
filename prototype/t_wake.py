import sys, time, os, signal
from drive import Session
base = sys.argv[1]
def hdr(t): print(f"\n##### {t}", flush=True)
def tail(s, n=14): print("\n".join(s.text().splitlines()[-n:]), flush=True)
def ev(s): print([ (r["event"], r.get("msg") or r.get("reason") or "") for r in s.log() if r["event"] not in("pre","post","rewrote")][-12:], flush=True)

hdr("A never-prompted session is woken")
s = Session(base + "/wake"); s.pump(7)
t = time.time(); s.send("@otter reply with exactly: PONG-A"); ok = s.until("stop", 1, 60)
print("woke+finished:", ok, round(time.time()-t,1), "s; waiters:", len(s.waiters())); tail(s); 

hdr("B idle after a turn; woken twice in a row (re-arming)")
for i in (1, 2):
    n = s.count("stop"); t = time.time(); s.send(f"@otter reply with exactly: PONG-B{i}")
    print(i, s.until("stop", n+1, 60), round(time.time()-t,1), "s; waiters:", len(s.waiters()))
tail(s)

hdr("C half-typed prompt")
s.type("this is my half typed dra"); n = s.count("stop"); s.send("@otter reply with exactly: PONG-C")
print("woke:", s.until("stop", n+1, 60)); tail(s)
s.type("ft text"); print("after typing more:"); tail(s, 5)
s.type("\x15"); s.pump(1)

hdr("D message while busy")
n = s.count("stop")
s.prompt("Run the bash command `cchat pause 6` and then, as a separate second call, `cchat pause 1`. Then finish.")
s.until("pre", s.count("pre")+1, 40); s.send("@otter also say PONG-D in your final answer")
print("finished:", s.until("stop", n+1, 90), "mid-turn deliveries:", s.count("delivered-mid-turn"), "waiters:", len(s.waiters())); tail(s, 18); ev(s)

hdr("E clean exit")
s.prompt("/exit"); s.pump(3); print("waiters:", s.waiters()); ev(s)

hdr("F SIGKILL")
s = Session(base + "/kill"); s.pump(7); print("before", len(s.waiters())); s.kill(); time.sleep(2); print("after", s.waiters()); ev(s)
