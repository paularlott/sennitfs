# same.py SEED SECONDS DIR_ON_A_DISK DIR_ON_A_MOUNT DIR_ON_ANOTHER_MOUNT
# Does the same random things in a folder on an ordinary disk and in one in SennitFS,
# through two mounts in turn, and compares all that a program can see: results, errors,
# contents, names, modes, owners, links and times. Ends with 1 at the first difference.
import ctypes, errno, os, random, stat, sys, time

seed, seconds = int(sys.argv[1]), float(sys.argv[2])
R = random.Random(seed)
ref, mounts = sys.argv[3], sys.argv[4:6]
libc = ctypes.CDLL(None, use_errno=True)
NAMES = ["a", "b", "c", "dd", "e e", "\u00fc", "long" * 20]
now = mounts[0]
fds = []  # [on disk, on the mount, path it was opened as, can read, can write, on which mount]
log = []
count = {}
back = 0
began = time.time_ns()


def stop(why):
    print(f"DIFFERENT seed {seed} after {len(log)} steps, {why}")
    for l in log[-25:]:
        print("   ", l)
    sys.exit(1)


def both(what, f, *paths):
    """f(root, n) on the disk (n 0) and on the mount (n 1): the same value or errno."""
    out = []
    for n, root in enumerate((ref, now)):
        try:
            out.append(f(root, n))
        except OSError as e:
            out.append("E" + errno.errorcode.get(e.errno, str(e.errno)))
    short = [x if not isinstance(x, bytes) or len(x) < 40 else f"{len(x)} bytes" for x in out]
    log.append(f"{now[:2]} uid {os.geteuid()} {what}: {short[0]!r}")
    if isinstance(out[0], int) and what.startswith("open"):
        return out
    if out[0] != out[1]:
        at = ""
        if isinstance(out[0], bytes) and isinstance(out[1], bytes):
            d = next((i for i, (x, y) in enumerate(zip(*out)) if x != y), min(map(len, out)))
            at = f", from byte {d}"
        stop(f"{what}: {short[0]!r} on the disk, {short[1]!r} on SennitFS{at}")
    return out


def tree(root):
    """All there is below root."""
    d = {}

    def walk(p):
        s = os.lstat(root + p)
        k = stat.S_IFMT(s.st_mode)
        d[p] = dict(kind=k, mode=stat.S_IMODE(s.st_mode), uid=s.st_uid, gid=s.st_gid, nlink=0 if k == stat.S_IFDIR else s.st_nlink,
                    size=0 if k == stat.S_IFDIR else s.st_size, mtime=s.st_mtime_ns, ctime=s.st_ctime_ns, ino=s.st_ino)
        if k == stat.S_IFDIR:
            for n in sorted(os.listdir(root + p)):
                walk(p + "/" + n)

    walk("")
    return d


def root_sees(root):
    u, g = os.geteuid(), os.getegid()
    os.seteuid(0), os.setegid(0)
    try:
        return tree(root)
    finally:
        os.setegid(g), os.seteuid(u)


SAME = ("kind", "mode", "uid", "gid", "nlink", "size")


def compare(a, b):
    if a.keys() != b.keys():
        stop(f"names: {sorted(a.keys() ^ b.keys())} only on {'the disk' if a.keys() - b.keys() else 'SennitFS'}")
    for p in a:
        for k in SAME:
            if a[p][k] != b[p][k]:
                stop(f"{k} of {p or '/'}: {a[p][k]} on the disk, {b[p][k]} on SennitFS")
    ids = {}
    for p in a:
        x, y = a[p]["mtime"], b[p]["mtime"]
        if (by_hand(x) or by_hand(y)) and x != y:
            stop(f"mtime of {p or '/'}: {(x - time.time_ns()) / 1e9} s from now on the disk, {(y - time.time_ns()) / 1e9} on SennitFS")
        if ids.setdefault(a[p]["ino"], b[p]["ino"]) != b[p]["ino"]:
            stop(f"{p} isn't the same file as its other name")


def by_hand(t):  # a time that o_utime and o_replace set, rather than the clock
    return not began - 60 * 10**9 < t < time.time_ns() + 60 * 10**9


def times(a0, b0, a1, b1, gone):
    """What changed its time on the disk did so on SennitFS, and nothing else did."""
    global back
    for p in a1:
        if p not in a0 or a0[p]["ino"] != a1[p]["ino"] or p not in b0:
            continue
        for k in ("mtime", "ctime"):
            x, y = a1[p][k] != a0[p][k], b1[p][k] != b0[p][k]
            # A change to what it was already leaves ctime here.
            if k == "ctime" and (not x or a1[p]["kind"] == stat.S_IFDIR or all(a1[p][f] == a0[p][f] for f in SAME + ("mtime",))):
                continue
            if x != y:
                if gone and a1[p]["kind"] == stat.S_IFDIR:
                    back += 1  # a file that was never saved went: see docs/design.md
                    continue
                stop(f"{k} of {p or '/'} {'changed' if x else 'stayed'} on the disk, and on SennitFS it went by {(b1[p][k] - b0[p][k]) / 1e6} ms")
            set_to = by_hand(a1[p][k])
            if k == "mtime" and set_to and a1[p][k] != b1[p][k]:
                stop(f"mtime of {p}: {a1[p][k]} on the disk, {b1[p][k]} on SennitFS")
            if k == "mtime" and x and not set_to and by_hand(b1[p][k]):
                stop(f"mtime of {p or '/'} is now on the disk, and {(b1[p][k] - time.time_ns()) / 1e9} s from now on SennitFS")
            if k == "mtime" and x and not set_to and b1[p][k] < b0[p][k] and not by_hand(a0[p][k]) and not (gone and a1[p]["kind"] == stat.S_IFDIR):
                stop(f"mtime of {p or '/'} went back by {(b0[p][k] - b1[p][k]) / 1e6} ms")


def name(kind=None):
    """A path that is there, if there is one of that kind."""
    l = [p for p in last[0] if p and (kind is None or last[0][p]["kind"] == kind)]
    return R.choice(l) if l else "/none"


def new():
    d = R.choice([p for p in last[0] if last[0][p]["kind"] == stat.S_IFDIR])
    return (d if d.count("/") < 4 else "") + "/" + R.choice(NAMES)


def some():
    return R.choice([name, new])()


def data():
    n = R.choice([0, 1, 100, 4095, 4096, 4097, 20000, 65536, 300000])
    return bytes([R.randrange(1, 256)]) * 7 + R.randbytes(max(0, n - 7)) if n > 7 else b"x" * n


def put(root, p, b, flags, mode):
    fd = os.open(root + p, flags, mode)
    try:
        for i in range(0, len(b), 50000):
            os.write(fd, b[i:i + 50000])
    finally:
        os.close(fd)
    return len(b)


def get(root, p):
    fd = os.open(root + p, os.O_RDONLY | os.O_NONBLOCK)
    try:
        b = b""
        while x := os.read(fd, 1 << 20):
            b += x
        return b
    finally:
        os.close(fd)


def content(fd):
    """What the file has, for root and also if it is open for writing only."""
    u = os.geteuid()
    os.seteuid(0)
    try:
        return get("", f"/proc/self/fd/{fd}")
    finally:
        os.seteuid(u)


def falloc(fd, mode, off, n):
    if libc.fallocate(fd, mode, ctypes.c_long(off), ctypes.c_long(n)) != 0:
        raise OSError(ctypes.get_errno(), "fallocate")


def step():
    """One thing. Says whether names went away from a folder."""
    op = R.choices(list(OPS), [w for w, _ in OPS.values()])[0]
    count[op] = count.get(op, 0) + 1
    return OPS[op][1]()


def o_write():
    p, b = some(), data()
    fl = os.O_WRONLY | R.choice([os.O_CREAT, os.O_CREAT | os.O_TRUNC, os.O_CREAT | os.O_EXCL, os.O_APPEND, os.O_CREAT | os.O_APPEND, 0])
    m = R.choice([0o644, 0o600, 0o666, 0o755, 0o444])
    both(f"write {p} flags {fl:o} {len(b)}", lambda r, n: put(r, p, b, fl, m))


def o_replace():  # as editors and rsync do
    p, b = some(), data()
    t = p.rsplit("/", 1)[0] + "/.tmp"
    both(f"write {t} {len(b)}", lambda r, n: put(r, t, b, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644))
    if R.random() < 0.5:
        at = R.randrange(10**9, 1700 * 10**15)
        both(f"utimens {t} {at}", lambda r, n: os.utime(r + t, ns=(at, at)))
    both(f"rename {t} {p}", lambda r, n: os.rename(r + t, r + p))
    return True


def o_read():
    p = some()
    both(f"read {p}", lambda r, n: get(r, p))


def o_mkdir():
    p, m = new(), R.choice([0o755, 0o700, 0o777, 0o2775, 0o1777])
    both(f"mkdir {p} {m:o}", lambda r, n: os.mkdir(r + p, m))


def o_rmdir():
    p = R.choice([lambda: name(stat.S_IFDIR), some])()
    both(f"rmdir {p}", lambda r, n: os.rmdir(r + p))
    return True


def o_unlink():
    p = name()
    both(f"unlink {p}", lambda r, n: os.unlink(r + p))
    return True


def o_rmtree():
    p = name(stat.S_IFDIR)

    def rm(root, n):
        k = 0
        for d, dirs, files in os.walk(root + p, topdown=False):
            for f in files:
                os.unlink(d + "/" + f); k += 1
            for f in dirs:
                f = d + "/" + f
                os.unlink(f) if os.path.islink(f) else os.rmdir(f); k += 1
        os.rmdir(root + p)
        return k
    if p != "/none" and os.geteuid() == 0:
        both(f"rm -r {p}", rm)
    return True


def o_rename():
    p, q = name(), some()
    both(f"rename {p} {q}", lambda r, n: os.rename(r + p, r + q))
    return True


def o_link():
    p, q = name(), new()
    both(f"link {p} {q}", lambda r, n: os.link(r + p, r + q, follow_symlinks=False))


def o_symlink():
    to, q = R.choice(["a", "../b", "nowhere", "x" * 300]), new()
    both(f"symlink {q}", lambda r, n: os.symlink(to, r + q))
    both(f"readlink {q}", lambda r, n: os.readlink(r + q))


def o_chmod():
    p, m = name(), R.choice([0o644, 0o600, 0o755, 0o777, 0o400, 0o2755, 0o4755, 0o000])
    if last[0].get(p, {}).get("kind") != stat.S_IFLNK:
        both(f"chmod {p} {m:o}", lambda r, n: os.chmod(r + p, m))


def o_chown():
    p, u, g = name(), R.choice([-1, 0, 1000, 1001]), R.choice([-1, 0, 1000, 1001])
    both(f"chown {p} {u}:{g}", lambda r, n: os.lchown(r + p, u, g))


def o_utime():
    p, at = name(), R.choice([R.randrange(0, 1700 * 10**15), time.time_ns() + 3600 * 10**9, 1])
    both(f"utimens {p} {at}", lambda r, n: os.utime(r + p, ns=(at, at), follow_symlinks=False))


def o_truncate():
    p, n = some(), R.choice([0, 1, 4096, 5000, 100000, 1 << 21])
    both(f"truncate {p} {n}", lambda r, _: os.truncate(r + p, n))


def o_open():
    if len(fds) > 5:
        return
    p, fl = some(), R.choice([os.O_RDONLY, os.O_RDWR, os.O_RDWR | os.O_CREAT, os.O_RDWR | os.O_CREAT | os.O_EXCL, os.O_RDWR | os.O_APPEND, os.O_WRONLY | os.O_TRUNC])
    x = both(f"open {p} {fl:o}", lambda r, n: os.open(r + p, fl | os.O_NONBLOCK, 0o644))
    if isinstance(x[0], int) != isinstance(x[1], int) or not isinstance(x[0], int) and x[0] != x[1]:
        stop(f"open {p}: {x[0]} on the disk, {x[1]} on SennitFS")
    if isinstance(x[0], int):
        fds.append((x[0], x[1], p, now))


def o_fd():
    l = [f for f in fds if f[3] == now]
    if not l:
        return
    f = R.choice(l)
    what = R.choice(["write", "write", "read", "stat", "truncate", "sync", "punch", "chmod", "utime", "close", "close"])
    off, b, n = R.randrange(0, 400000), data(), R.randrange(1, 100000)
    t = f"{what} the open {f[2]} at {off}"
    s = os.fstat(f[0])
    if stat.S_ISDIR(s.st_mode) and s.st_ino not in [x["ino"] for x in last[0].values()] and what != "close":
        return  # a folder that was removed: ESTALE, as over NFS
    if what == "write":
        both(t + f" {len(b)}", lambda r, i: os.pwrite(f[i], b, off))
    elif what == "read":
        both(t, lambda r, i: os.pread(f[i], n, off))
    elif what == "stat":
        both(t, lambda r, i: (lambda s: (s.st_mode, s.st_uid, s.st_gid, 0 if stat.S_ISDIR(s.st_mode) else (s.st_size, s.st_nlink)))(os.fstat(f[i])))
    elif what == "truncate":
        both(t, lambda r, i: os.ftruncate(f[i], off))
    elif what == "sync":
        both(t, lambda r, i: os.fsync(f[i]))
    elif what == "punch":
        if stat.S_ISREG(s.st_mode) and not content(f[0])[off:off + n].strip(b"\0"):
            return  # a hole already, so there is nothing to do, which leaves the times here
        both(t + f" {n}", lambda r, i: falloc(f[i], 3, off, n))
    elif what == "chmod":
        both(t, lambda r, i: os.fchmod(f[i], 0o640))
    elif what == "utime":
        both(t, lambda r, i: os.utime(f[i], ns=(5 * 10**17, 6 * 10**17)))
    else:
        both(t, lambda r, i: os.close(f[i]))
        fds.remove(f)


OPS = dict(write=(14, o_write), replace=(8, o_replace), read=(8, o_read), mkdir=(7, o_mkdir), rmdir=(3, o_rmdir), unlink=(7, o_unlink), rmtree=(1, o_rmtree),
           rename=(9, o_rename), link=(4, o_link), symlink=(3, o_symlink), chmod=(5, o_chmod), chown=(4, o_chown), utime=(4, o_utime), truncate=(4, o_truncate),
           open=(6, o_open), fd=(18, o_fd))

os.umask(0o022)
for d in (ref, mounts[0]):
    os.mkdir(d)
    os.chmod(d, 0o777)
last = (root_sees(ref), root_sees(now))
end, turns = time.time() + seconds, 0
while time.time() < end:
    if R.random() < 0.01:  # the other mount goes on, a moment later
        for f in [f for f in fds if f[3] == now]:
            both(f"close {f[2]}", lambda r, i: os.close(f[i]))
            fds.remove(f)
        a, b = root_sees(ref), root_sees(now)
        compare(a, b)
        was = b
        now = mounts[1] if now == mounts[0] else mounts[0]
        turns += 1
        time.sleep(1.5)
        b = root_sees(now)
        log.append(f"-- now {now}")
        compare(a, b)
        for p in b:
            if b[p]["mtime"] != was[p]["mtime"]:
                stop(f"mtime of {p or '/'} is another on the other mount, by {(b[p]['mtime'] - was[p]['mtime']) / 1e6} ms")
            if b[p]["kind"] == stat.S_IFREG and get(ref, p) != get(now, p):
                stop(f"content of {p} is another on the other mount")
        last = (a, b)
    u = R.choice([0, 0, 0, 1000])
    if R.random() < 0.3:
        time.sleep(R.choice([0.004, 0.02, 0.02, 0.02, 0.3]))
    else:
        time.sleep(0.002)
    b = root_sees(now)
    for p in b:
        if p not in last[1] or any(b[p][k] != last[1][p][k] for k in SAME + ("mtime",)):
            stop(f"{p or '/'} changed while nobody did anything: {last[1].get(p)} {b[p]}")
    os.setegid(u), os.seteuid(u)
    gone = step()
    os.seteuid(0), os.setegid(0)
    a, b = root_sees(ref), root_sees(now)
    compare(a, b)
    times(*last, a, b, gone)
    last = (a, b)
print(f"SAME seed {seed}: {len(log)} steps, {turns} times to the other mount, {back} times a folder's time went back with a file that was never saved")
