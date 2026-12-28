"""New files in folders that one mount holds, and what the other sees of them."""
import multiprocessing, os, random, shutil, sys, tempfile, time

a, b = sys.argv[1:3]
multiprocessing.set_start_method("fork")
failed = False


def check(name, good, more=""):
    global failed
    print("ok" if good else "FAIL", name, "" if good else more, flush=True)
    failed = failed or not good


def make(d, name, data, mode=0o640, mtime=1_000_000_000):
    """As rsync does."""
    f = os.open(f"{d}/.{name}.tmp", os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
    os.write(f, data)
    os.close(f)
    os.chown(f"{d}/.{name}.tmp", 12, 34)
    os.chmod(f"{d}/.{name}.tmp", mode)
    os.utime(f"{d}/.{name}.tmp", (mtime, mtime))
    os.rename(f"{d}/.{name}.tmp", f"{d}/{name}")


def shown(path):
    s = os.stat(path)
    return s.st_uid, s.st_gid, s.st_mode & 0o7777, s.st_mtime, s.st_size, open(path, "rb").read()


for k in range(3):  # so that later folders are held from the start
    os.mkdir(f"{a}/warm{k}")
    for n in range(20):
        make(f"{a}/warm{k}", str(n), b"x")

bad = []
for k in range(30):
    os.mkdir(f"{a}/d{k}")
    for n in range(40):
        make(f"{a}/d{k}", f"f{n}", b"%d %d" % (k, n) * (n * 7 + 1), 0o600 + n % 8, 1_000_000_000 + n)
    look = [n for n in range(40)]
    random.shuffle(look)
    if k % 2:
        l = sorted(os.listdir(f"{b}/d{k}"))
        if l != sorted(f"f{n}" for n in range(40)):
            bad.append((k, l))
    for n in look[:10] if k % 3 else look:
        want = (12, 34, 0o600 + n % 8, 1_000_000_000 + n, len(b"%d %d" % (k, n)) * (n * 7 + 1), b"%d %d" % (k, n) * (n * 7 + 1))
        for m in a, b:
            if shown(f"{m}/d{k}/f{n}") != want:
                bad.append((m, k, n, shown(f"{m}/d{k}/f{n}")[:5]))
check("the other mount sees every file at once, and whole", not bad, bad[:3])

os.mkdir(f"{a}/t")
for n in range(300):
    with tempfile.NamedTemporaryFile(dir=f"{a}/t") as f:  # removed when closed
        f.write(b"x" * n)
        f.flush()
        assert os.path.getsize(f.name) == n
check("temporary files leave nothing", os.listdir(f"{b}/t") == [] and os.listdir(f"{a}/t") == [])

f = open(f"{a}/t/open", "w+b", buffering=0)
f.write(b"one")
check("a file still open is seen", os.listdir(f"{b}/t") == ["open"])
f.write(b"two")
os.fsync(f.fileno())
check("and what is written later", open(f"{b}/t/open", "rb").read() == b"onetwo")
os.unlink(f"{a}/t/open")
f.write(b"three")
f.seek(0)
check("removed while open", f.read() == b"onetwothree" and not os.path.exists(f"{b}/t/open"))
f.close()

f = open(f"{a}/t/gone", "w+b", buffering=0)
f.write(b"one")
os.unlink(f"{a}/t/gone")
f.write(b"two")
f.seek(0)
check("removed before anybody knew of it", f.read() == b"onetwo" and os.fstat(f.fileno()).st_size == 6)
f.close()

os.mkdir(f"{a}/r")
make(f"{a}/r", "x", b"old")
make(f"{a}/r", "y", b"new")
os.rename(f"{a}/r/y", f"{a}/r/x")
check("one new file over another", open(f"{b}/r/x", "rb").read() == b"new" and os.listdir(f"{b}/r") == ["x"])
make(f"{a}/r", "z", b"z")
os.mkdir(f"{a}/r2")
os.rename(f"{a}/r/z", f"{a}/r2/z")
check("moved to another folder", open(f"{b}/r2/z", "rb").read() == b"z" and os.listdir(f"{b}/r") == ["x"])
os.rename(f"{a}/r2", f"{a}/r3")
check("in a folder that is renamed", open(f"{b}/r3/z", "rb").read() == b"z")
make(f"{a}/r3", "w", b"w")
os.rename(f"{b}/r3", f"{b}/r4")
check("renamed by the other", sorted(os.listdir(f"{b}/r4")) == ["w", "z"] and open(f"{b}/r4/w", "rb").read() == b"w")
make(f"{a}/r", "last", b"last")
shutil.rmtree(f"{b}/r")
check("removed by the other", "r" not in os.listdir(b))
time.sleep(1.1)
check("and gone on the first", not os.path.exists(f"{a}/r"))

os.mkdir(f"{a}/m")
data = os.urandom(3_500_000)
with open(f"{a}/m/big", "wb") as f:
    f.write(data)
with open(f"{a}/m/holes", "wb") as f:
    f.seek(2_500_000)
    f.write(b"end")
with open(f"{a}/m/cut", "wb") as f:
    f.write(b"x" * 5000)
    f.flush()
    os.ftruncate(f.fileno(), 10)
check("larger ones", open(f"{b}/m/big", "rb").read() == data)
check("with holes", open(f"{b}/m/holes", "rb").read() == b"\0" * 2_500_000 + b"end")
check("cut short", open(f"{b}/m/cut", "rb").read() == b"x" * 10)
with open(f"{a}/m/huge", "wb") as f:
    for n in range(80):
        f.write(bytes([n]) * (1 << 20))
check("a huge one", all(x == bytes([n]) * (1 << 20) for n, x in enumerate(iter(lambda f=open(f"{b}/m/huge", "rb"): f.read(1 << 20), b""))) and os.path.getsize(f"{b}/m/huge") == 80 << 20)

bad = []
for n in range(12):  # around where saving begins before the file is closed
    mb = 28 + n * 2
    with open(f"{a}/m/.t", "xb") as f:
        for k in range(mb):
            f.write(bytes([k]) * (1 << 20))
    os.chown(f"{a}/m/.t", 12, 34)
    os.utime(f"{a}/m/.t", (1_000_000_000 + n, 1_000_000_000 + n))
    os.rename(f"{a}/m/.t", f"{a}/m/l{n}")
    if n % 3 == 0:
        time.sleep(0.5)
    for m in (b, a) if n % 2 else (a, b):
        s = os.stat(f"{m}/m/l{n}")
        if (s.st_size, s.st_mtime, s.st_uid) != (mb << 20, 1_000_000_000 + n, 12):
            bad.append((m, mb, s.st_size >> 20, s.st_mtime, s.st_uid))
time.sleep(1.5)
bad += [(m, 28 + 2 * n, s.st_mtime) for m in (a, b) for n in range(12) for s in [os.stat(f"{m}/m/l{n}")] if s.st_mtime != 1_000_000_000 + n or s.st_size != (28 + 2 * n) << 20]
check("large files have their size and time at once", not bad, bad)


def filler(d, who, start, q):
    start.wait()
    won = 0
    for n in range(400):
        make(d, f"{who}-{n}", b"%d" % n)
        if n % 4 == 0:
            try:
                os.close(os.open(f"{d}/same{n}", os.O_CREAT | os.O_EXCL | os.O_WRONLY))
                won += 1
            except FileExistsError:
                pass
    q.put(won)


os.mkdir(f"{a}/both")
start, q = multiprocessing.Event(), multiprocessing.Queue()
ps = [multiprocessing.Process(target=filler, args=(f"{m}/both", k, start, q)) for k, m in enumerate((a, b, a, b))]
[p.start() for p in ps]
start.set()
wins = sum(q.get(timeout=100) for _ in ps)
[p.join() for p in ps]
check("both filling one folder: each name made once", wins == 100, wins)
check("and all of it there", len(os.listdir(f"{a}/both")) == len(os.listdir(f"{b}/both")) == 1700, (len(os.listdir(f"{a}/both")), len(os.listdir(f"{b}/both"))))

sys.exit(failed)
