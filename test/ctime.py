# ctime.py MOUNT OTHER: the times that a new file, a written one, one with another mode
# and a new folder are shown to have stay when they are saved, here and on another mount.
import os, sys, threading, time
here, other = sys.argv[1:3]
bad, n, lock = [], 0, threading.Lock()
def times(p):
    s = os.stat(p); return s.st_ctime_ns, s.st_mtime_ns
def one(k):
    global n
    for i in range(4):
        d = f"{here}/ctime/{k}-{i}"; os.makedirs(d); l = []
        for j in range(40):
            p = f"{d}/{j}"
            if j % 5 == 4:
                os.mkdir(p)
            else:
                fd = os.open(p, os.O_CREAT | os.O_RDWR, 0o644)
                if j % 5 > 0: os.write(fd, b"x" * (3000 if j % 2 else 300000))
                if j % 5 == 2: os.fchmod(fd, 0o664)
                os.close(fd)
                if j % 5 == 3: os.utime(p, (5, 5)); os.chmod(p, 0o755)
            l.append((p, times(p))); time.sleep(0.005)
        time.sleep(1.5)
        for p, was in l:
            a, b = times(p), times(other + p[len(here):])
            with lock:
                n += 1
                if a != was or b != was: bad.append((p, [(x - y) / 1e6 for x, y in zip(a + b, was + was)]))
t = [threading.Thread(target=one, args=(k,)) for k in range(8)]
for x in t: x.start()
for x in t: x.join()
for b in bad[:5]: print("moved, in ms:", *b)
print(f"{n} files and folders, {len(bad)} of them with a time that moved")
sys.exit(bool(bad) or n < 1000)
