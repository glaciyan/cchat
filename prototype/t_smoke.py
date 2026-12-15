import sys
from drive import Session
s = Session(sys.argv[1]); s.pump(8); print(s.text()); print(s.log()); print(s.waiters())
s.type("\x03"); s.type("\x03"); s.pump(3); print("after exit", s.waiters())
