# The first program of the guest in test/vm.sh. It does what it is told over the
# second serial line, a line of JSON each, and says on the third what it has synced.
import hashlib, json, os, random, sqlite3, struct, subprocess, threading, time, tty
os.environ.update(PATH="/usr/sbin:/usr/bin:/sbin:/bin", HOME="/root")
for what, at in ("proc", "/proc"), ("sysfs", "/sys"), ("devtmpfs", "/dev"), ("tmpfs", "/tmp"):
    subprocess.run(["mount", "-t", what, what, at], stderr=subprocess.DEVNULL)
subprocess.run(["mount", "-o", "remount,rw", "/"])
def line(path):
    fd = os.open(path, os.O_RDWR | os.O_NOCTTY); tty.setraw(fd); return os.fdopen(fd, "r+b", buffering=0)
control, acks = line("/dev/ttyS1"), line("/dev/ttyS2")
said, stop, threads, slow, errors, count = threading.Lock(), threading.Event(), [], {}, [], {}
SLOTS = 16384
def content(n): return hashlib.sha256(str(n).encode()).digest() * (1 + n % 300)
def did(what, began, say):
    took = time.monotonic() - began
    count[what] = count.get(what, 0) + 1
    slow[what] = max(slow.get(what, 0), took)
    if say:
        with said: acks.write(f"{say} {len(say.replace(' ', ''))}\n".encode())
def slots(first):
    fd, n = os.open("/w/slots", os.O_RDWR | os.O_CREAT), first
    while not stop.is_set():
        n += 1; at = random.randrange(SLOTS); t = time.monotonic()
        os.pwrite(fd, struct.pack("<Q", n) * 512, at * 4096); os.fdatasync(fd); did("4 KB", t, f"s {at} {n}")
def rows(first):
    c = sqlite3.connect("/w/db", isolation_level=None)
    c.execute("pragma journal_mode=wal"); c.execute("pragma synchronous=full"); c.execute("create table if not exists t(id integer primary key, v text)")
    n = c.execute("select coalesce(max(id), 0) from t").fetchone()[0]
    while not stop.is_set():
        n += 1; t = time.monotonic(); c.execute("insert into t values(?, ?)", (n, "x" * 200)); did("SQLite", t, f"r {n}")
def files(first):
    n = first; os.makedirs("/w/f", exist_ok=True); d = os.open("/w/f", os.O_RDONLY)
    while not stop.is_set():
        n += 1; t = time.monotonic()
        with open(f"/w/f/{n}", "wb") as f: f.write(content(n)); f.flush(); os.fsync(f.fileno())
        os.fsync(d); did("file", t, f"f {n}")
        if n % 50 == 0: time.sleep(.2)
def unsynced(first):
    b = os.urandom(1 << 20)
    while not stop.is_set():
        with open("/w/big", "wb") as f:
            for _ in range(32): f.write(b); time.sleep(.02)
def reads(first): # past all caches of the guest
    import mmap
    while not os.path.exists("/w/slots") or os.path.getsize("/w/slots") < 4096: time.sleep(.01)
    fd, b = os.open("/w/slots", os.O_RDONLY | os.O_DIRECT), mmap.mmap(-1, 4096)
    while not stop.is_set():
        t = time.monotonic(); os.preadv(fd, [b], random.randrange(os.path.getsize("/w/slots") // 4096) * 4096); did("read", t, ""); time.sleep(.002)
def loop(fn, first):
    try: fn(first)
    except Exception as e: errors.append(f"{fn.__name__}: {e!r}")
def check(r):
    bad = []
    with open("/w/slots", "rb") as f:
        for at, n in r["slots"]:
            f.seek(at * 4096); b = f.read(4096)
            if len(b) < 4096 or b != b[:8] * 512 or struct.unpack("<Q", b[:8])[0] < n: bad.append(f"slot {at}: not {n} or later")
    c = sqlite3.connect("/w/db")
    if (x := c.execute("pragma integrity_check").fetchone()[0]) != "ok": bad.append("SQLite: " + x)
    if (x := c.execute("select count(*), max(id) from t").fetchone())[0] < r["rows"] or x[0] != (x[1] or 0): bad.append(f"SQLite has {x}, not {r['rows']}")
    for n in r["files"]:
        try:
            if open(f"/w/f/{n}", "rb").read() != content(n): bad.append(f"file {n} is wrong")
        except OSError as e: bad.append(repr(e))
    return bad
def do(r):
    global threads
    if r["do"] == "sh":
        p = subprocess.run(r["sh"], shell=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT); return [p.returncode, p.stdout.decode(errors="replace")]
    if r["do"] == "write":
        os.makedirs("/w", exist_ok=True); stop.clear(); slow.clear(); count.clear(); errors.clear()
        threads = [threading.Thread(target=loop, args=(f, r["first"]), daemon=True) for f in (slots, rows, files, unsynced, reads)]
        for t in threads: t.start()
    if r["do"] == "slow":
        x = dict(slow); slow.clear(); return x
    if r["do"] == "stop":
        stop.set()
        for t in threads: t.join()
        return {"slow": slow, "count": count, "errors": errors, "kernel": subprocess.run("dmesg | grep -iE 'i/o error|ext4-fs (error|warning)|hung|blocked for'", shell=True, capture_output=True).stdout.decode()}
    if r["do"] == "check": return check(r)
    if r["do"] == "off":
        subprocess.run("sync; mount -o remount,ro /; echo o >/proc/sysrq-trigger", shell=True); time.sleep(60)
control.write(b'"up"\n')
buf = b""
while True:
    b = control.read(65536)
    if not b: time.sleep(.01); continue
    buf += b
    while b"\n" in buf:
        l, buf = buf.split(b"\n", 1)
        try: a = {"ok": do(json.loads(l))}
        except Exception as e: a = {"failed": repr(e)}
        control.write(json.dumps(a).encode() + b"\n")
