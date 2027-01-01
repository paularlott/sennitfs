# See promises.sh. Each way does one step after another, numbered, and notes the
# number once it was told that the step is safe. What is there afterwards has to be
# at least as new as that, and whole.
import mmap, os, random, signal, sqlite3, sys, threading, time

cmd, top, log = sys.argv[1:4]


def sync(p, flags=os.O_RDONLY):
    f = os.open(p, flags)
    try: os.fsync(f)
    finally: os.close(f)


def put(p, data, flags=0, safe=True):
    f = os.open(p, os.O_WRONLY | os.O_CREAT | flags, 0o644)
    try:
        os.write(f, data)
        if safe: os.fsync(f)
    finally: os.close(f)


def body(v): return b'%010d' % v * 300


def version(data):  # of body
    v = int(data[:10])
    if data != body(v): raise ValueError('a mix')
    return v


def read(p):
    with open(p, 'rb') as f: return f.read()


def upto(d, name):  # all from 1 to this are there
    there = set(os.listdir(d)); n = 0
    while name % (n + 1) in there: n += 1
    return n


class Way:
    def __init__(self, d): self.d = d; self.p = d + '/x'
    def begin(self): put(self.p, body(0))
    def seen(self): return version(read(self.p))


class NewFile(Way):  # written and synced, its folder not
    def step(self, v): put(f'{self.d}/f{v}', body(v))
    def seen(self):
        n = upto(self.d, 'f%d')
        for v in range(1, n + 1):
            if version(read(f'{self.d}/f{v}')) != v: raise ValueError(f'f{v} is another')
        return n


class Overwrite(Way):
    def step(self, v):
        f = os.open(self.p, os.O_WRONLY); os.pwrite(f, body(v), 0); os.fdatasync(f); os.close(f)


class SyncedWrites(Way):
    def step(self, v):
        f = os.open(self.p, os.O_WRONLY | (os.O_SYNC if v % 2 else os.O_DSYNC)); os.write(f, body(v)); os.close(f)


class Mapped(Way):
    def begin(self): super().begin(); self.f = os.open(self.p, os.O_RDWR); self.m = mmap.mmap(self.f, 3000)
    def step(self, v):
        self.m[:] = body(v); self.m.flush()


class Append(Way):
    def begin(self): put(self.p, b'')
    def step(self, v): put(self.p, b'%010d' % v, os.O_APPEND)
    def seen(self):
        s = read(self.p); n = len(s) // 10
        if s != b''.join(b'%010d' % v for v in range(1, n + 1)): raise ValueError('wrong records')
        return n


class Shorten(Way):
    def begin(self): put(self.p, b'z' * 50000)
    def step(self, v):
        f = os.open(self.p, os.O_WRONLY); os.ftruncate(f, 50000 - v); os.fsync(f); os.close(f)
    def seen(self): return 50000 - os.stat(self.p).st_size


class Replace(Way):  # as editors and package managers do
    def step(self, v): put(self.d + '/tmp', body(v)); os.rename(self.d + '/tmp', self.p); sync(self.d)


class Remove(Way):  # what SQLite goes by: nothing syncs the folder
    def begin(self): pass
    def step(self, v): put(f'{self.d}/j', body(v)); os.unlink(f'{self.d}/j')
    def after(self, v):  # v is promised, and v + 1 may have begun
        try: s = read(f'{self.d}/j')
        except FileNotFoundError: return None
        if s and int(s[:10]) <= v: return f'file {int(s[:10])} is back'


class RemoveUnsynced(Remove):
    def step(self, v): put(f'{self.d}/j', body(v), safe=False); os.unlink(f'{self.d}/j'); sync(self.d)


class MakeFolders(Way):
    def begin(self): pass
    def step(self, v): os.mkdir(f'{self.d}/f{v}'); sync(self.d)
    def seen(self): return upto(self.d, 'f%d')


class RemoveFolders(Way):
    def begin(self): pass
    def step(self, v): os.mkdir(f'{self.d}/r'); sync(self.d); os.rmdir(f'{self.d}/r'); sync(self.d); put(f'{self.d}/n', b'%010d' % v)
    def seen(self): return int(read(f'{self.d}/n'))


class RenameFolder(Way):
    def begin(self): os.mkdir(f'{self.d}/v0'); put(f'{self.d}/v0/in', b'in')
    def step(self, v): os.rename(f'{self.d}/v{v-1}', f'{self.d}/v{v}'); sync(self.d)
    def seen(self):
        l = os.listdir(self.d)
        if len(l) != 1 or read(f'{self.d}/{l[0]}/in') != b'in': raise ValueError(l)
        return int(l[0][1:])


class MoveAcross(Way):  # from one folder to another, both synced
    def begin(self): os.mkdir(self.d + '/a'); os.mkdir(self.d + '/b'); put(self.d + '/a/0', b'in')
    def step(self, v):
        a, b = ('a', 'b') if v % 2 else ('b', 'a')
        os.rename(f'{self.d}/{a}/{v-1}', f'{self.d}/{b}/{v}'); sync(self.d + '/a'); sync(self.d + '/b')
    def seen(self):
        l = os.listdir(self.d + '/a') + os.listdir(self.d + '/b')
        if len(l) != 1: raise ValueError(l)
        return int(l[0])


class Links(Way):
    def step(self, v): (os.link if v % 2 else os.symlink)(self.p, f'{self.d}/f{v}'); sync(self.d)
    def seen(self): return upto(self.d, 'f%d')


class Mode(Way):
    def step(self, v):
        f = os.open(self.p, os.O_RDONLY); os.fchmod(f, 0o400 + v % 256); os.fsync(f); os.close(f)
    def after(self, v):
        m = os.stat(self.p).st_mode & 0o777
        if m not in (0o400 + v % 256, 0o400 + (v + 1) % 256) and v: return f'mode {m:o} after {v}'


class Times(Way):
    def step(self, v): os.utime(self.p, (v, v)); sync(self.p)
    def seen(self): t = int(os.stat(self.p).st_mtime); return t if t < 10**9 else 0


class EmptyFiles(Way):  # only the folder is synced
    def begin(self): pass
    def step(self, v): open(f'{self.d}/f{v}', 'w').close(); sync(self.d)
    def seen(self): return upto(self.d, 'f%d')


class FolderSync(Way):  # five files, and only their folder is synced. syncfs never gets to a mount
    def begin(self): pass
    def step(self, v):
        for n in range(5): put(f'{self.d}/f{v*5-4+n}', body(v), safe=False)
        sync(self.d)
    def seen(self):
        n = upto(self.d, 'f%d') // 5
        for v in range(1, n + 1):
            for k in range(5):
                if version(read(f'{self.d}/f{v*5-4+k}')) != v: raise ValueError(f'{v} is another')
        return n


class CopyRange(Way):
    def begin(self): put(self.d + '/big', os.urandom(100000))
    def step(self, v):
        a, b = os.open(self.d + '/big', os.O_RDONLY), os.open(f'{self.d}/f{v}', os.O_WRONLY | os.O_CREAT)
        left = 100000
        while left: left -= os.copy_file_range(a, b, left)
        os.fsync(b); os.close(a); os.close(b)
    def seen(self):
        n, s = upto(self.d, 'f%d'), read(self.d + '/big')
        for v in range(1, n + 1):
            if read(f'{self.d}/f{v}') != s: raise ValueError(f'f{v} is another')
        return n


class Sqlite(Way):
    def open(self, wait): return sqlite3.connect(self.p, isolation_level=None, timeout=wait, check_same_thread=False)
    def begin(self):
        self.c = self.open(5); self.c.execute('pragma journal_mode=' + self.mode); self.c.execute('pragma synchronous=full')
        self.c.execute('create table t(id integer primary key, v text)')
    def step(self, v): self.c.execute('insert into t values(?, ?)', (v, 'x' * 200))
    def seen(self):
        c = self.open(150)
        if (r := c.execute('pragma integrity_check').fetchone()[0]) != 'ok': raise ValueError(r)
        n, m = c.execute('select count(*), coalesce(max(id), 0) from t').fetchone()
        if n != m: raise ValueError('one is missing in between')
        return n


ways = {c.__name__: c for c in (NewFile, Overwrite, SyncedWrites, Mapped, Append, Shorten, Replace, Remove, RemoveUnsynced, MakeFolders, RemoveFolders, RenameFolder, MoveAcross, Links, Mode, Times, EmptyFiles, FolderSync, CopyRange)}
for mode in ('delete', 'truncate', 'persist', 'wal'): ways['Sqlite_' + mode] = type('Sqlite_' + mode, (Sqlite,), {'mode': mode})


def work(n, way, out):  # out has the step of each that is safe, and then which is to kill, and whether it did
    v = 0
    try:
        way.begin(); out[n] = 1
        while True:
            way.step(v + 1); v += 1; out[n] = v + 1
            if out[-2] == n + 1: out[-1] = 1; os.kill(pid, signal.SIGKILL); return  # that moment
    except (OSError, ValueError, sqlite3.Error) as e:
        if not out[-1]:
            with open(log + '.error', 'a') as f: f.write(f'{way.d} {v}: {e}\n')


if cmd == 'burst':  # as many files as eight can make in five seconds, none of them synced
    pid = int(sys.argv[4]); os.makedirs(top); kids = []; until = time.time() + 5
    for w in range(8):
        k = os.fork()
        if k: kids.append(k); continue
        with open(f'{log}-{w}', 'w') as f:
            try:
                for n in range(10**9):
                    if time.time() > until: break
                    put(f'{top}/{w}-{n}', body(n), safe=False); f.write(f'{time.time()} {w}-{n}\n')
            except OSError: pass
        os._exit(0)
    for k in kids: os.waitpid(k, 0)
    os.kill(pid, signal.SIGKILL)
    with open(log, 'w') as f: f.write(str(time.time()))
    os._exit(0)
if cmd == 'lost':
    end, made, lost = float(read(log)), 0, []
    for w in range(8):
        for l in open(f'{log}-{w}'):
            at, name = l.split(); made += 1
            try: version(read(f'{top}/{name}'))
            except (OSError, ValueError): lost.append(end - float(at))
    late = sum(a > 1 for a in lost)
    print(f'{"FAIL" if late else "ok"} {made} files made at once without a sync: {len(lost)} lost, the oldest closed {max(lost, default=0):.2f} s before, {late} more than a second')
    sys.exit(bool(late))

if cmd == 'run':
    pid, turn = int(sys.argv[4]), int(sys.argv[5])
    for name in ways: os.makedirs(f'{top}/{name}')
    # In another process, as one that has a file mapped dies with the mount.
    out = memoryview(mmap.mmap(-1, 8 * (len(ways) + 2))).cast('q')
    if not (k := os.fork()):
        for n, (name, c) in enumerate(ways.items()): threading.Thread(target=work, args=(n, c(f'{top}/{name}'), out), daemon=True).start()
        time.sleep(1000)
    time.sleep(4 + random.random())
    out[-2] = turn % len(ways) + 1  # by whoever does this, right after it was told that it is safe
    for _ in range(100):
        time.sleep(.1)
        if out[-1]: break
    else:
        with open(log + '.error', 'a') as f: f.write('it got stuck before it could kill the mount\n')
        os.kill(pid, signal.SIGKILL)
    time.sleep(1)
    with open(log, 'w') as f:
        for n, name in enumerate(ways): f.write(f'{name} {out[n] - 1}\n')
    os.kill(k, signal.SIGKILL); time.sleep(.5)
    if os.waitpid(k, os.WNOHANG)[0] == 0:
        print('note: the kernel still waited for the mount that was killed, until umount -f', flush=True)
        os.system(f'umount -f {os.path.dirname(top)} 2>/dev/null')
        os.waitpid(k, 0)
    os._exit(0)

bad, steps = [], 0
if os.path.exists(log + '.error'): bad = ['before it was killed: ' + l.strip() for l in open(log + '.error')]
for l in open(log):
    name, rest = l.rstrip('\n').split(' ', 1)
    told = int(rest); w = ways[name](f'{top}/{name}'); steps += max(told, 0)
    if told < 1: bad.append(f'{name} did nothing'); continue
    try:
        if hasattr(w, 'after'): r = w.after(told)
        else: n = w.seen(); r = None if n >= told else f'{told} was safe, and {n} is there'
        if r: bad.append(f'{name}: {r}')
    except Exception as e: bad.append(f'{name}, {told} was safe: {type(e).__name__} {e}')
print(f'{"FAIL" if bad else "ok"} {sys.argv[4]}: {steps} steps that were safe, in {len(ways)} ways', *bad, sep='\n     ', flush=True)
sys.exit(bool(bad))
