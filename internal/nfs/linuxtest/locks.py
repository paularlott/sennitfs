"""Checks that need more than a shell: O_EXCL races, and locks between mounts."""
import errno, fcntl, multiprocessing, os, signal, struct, sys, time

what, a, b = sys.argv[1:4]
multiprocessing.set_start_method("fork")
failed = False


def check(name, good, more=""):
    global failed
    print("ok" if good else "FAIL", name, "" if good else more, flush=True)
    failed = failed or not good


def maker(d, names, start, q):
    won = 0
    start.wait()
    for n in range(names):
        try:
            os.close(os.open(f"{d}/excl{n}", os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o640))
            won += 1
        except FileExistsError:
            pass
    q.put(won)


def lock(f, kind, start=0, length=0, wait=False):
    """An fcntl lock. True if it was had."""
    try:
        fcntl.fcntl(f, fcntl.F_SETLKW if wait else fcntl.F_SETLK, struct.pack("hhqqi", kind, 0, start, length, 0))
        return True
    except OSError as e:
        if e.errno in (errno.EAGAIN, errno.EACCES):
            return False
        raise


def child(fn, *args):
    """Runs fn in another process, and returns what it does."""
    q = multiprocessing.Queue()
    p = multiprocessing.Process(target=lambda: q.put(fn(*args)))
    p.start()
    r = q.get(timeout=100)
    p.join()
    return r


def try_lock(path, *args):
    with open(path, "r+") as f:
        return lock(f, *args)


def try_flock(path, kind):
    with open(path, "r+") as f:
        try:
            fcntl.flock(f, kind | fcntl.LOCK_NB)
            return True
        except BlockingIOError:
            return False


def add(path, n):
    """Counts up in a file, under a lock."""
    for _ in range(n):
        with open(path, "r+") as f:
            fcntl.lockf(f, fcntl.LOCK_EX)
            v = int(f.read() or 0)
            f.seek(0)
            f.write(str(v + 1))
            f.flush()
            fcntl.lockf(f, fcntl.LOCK_UN)
    return True


if what == "excl":
    names, each = 100, 6
    start, q = multiprocessing.Event(), multiprocessing.Queue()
    ps = [multiprocessing.Process(target=maker, args=((a, b)[k % 2], names, start, q)) for k in range(each)]
    [p.start() for p in ps]
    start.set()
    wins = [q.get() for _ in ps]
    check("each name was made once", sum(wins) == names, wins)
    st = os.stat(f"{b}/excl0")
    check("with its mode", st.st_mode & 0o7777 == 0o640, oct(st.st_mode))

if what == "locks":
    f = open(f"{a}/l", "w+")
    check("a lock", lock(f, fcntl.F_WRLCK, 0, 100))
    check("conflicts on the other mount", not child(try_lock, f"{b}/l", fcntl.F_WRLCK, 50, 10))
    check("for reading too", not child(try_lock, f"{b}/l", fcntl.F_RDLCK, 50, 10))
    check("but not beside it", child(try_lock, f"{b}/l", fcntl.F_WRLCK, 100, 10))
    r = open(f"{b}/l", "r+")
    got = struct.unpack("hhqqi4x", fcntl.fcntl(r, fcntl.F_GETLK, struct.pack("hhqqi4x", fcntl.F_WRLCK, 0, 0, 0, 0)))
    check("F_GETLK shows it", got[0] == fcntl.F_WRLCK and got[2:4] == (0, 100), got)
    f.write("written under the lock")
    f.flush()
    lock(f, fcntl.F_UNLCK)
    check("and is free again", lock(r, fcntl.F_WRLCK, 0, 100))
    check("with what was written", r.read() == "written under the lock")
    r.close()

    g = open(f"{a}/l", "r+")
    fcntl.flock(g, fcntl.LOCK_EX)
    check("flock conflicts", not child(try_flock, f"{b}/l", fcntl.LOCK_EX))
    fcntl.flock(g, fcntl.LOCK_UN)
    check("and is free again", child(try_flock, f"{b}/l", fcntl.LOCK_EX))
    os.rename(f"{b}/l", f"{b}/l2")
    fcntl.flock(g, fcntl.LOCK_EX)
    check("a lock follows a rename", not child(try_flock, f"{b}/l2", fcntl.LOCK_EX))
    g.close()
    check("closing frees it", child(try_flock, f"{b}/l2", fcntl.LOCK_EX))

    open(f"{a}/count", "w").close()
    ps = [multiprocessing.Process(target=add, args=(f"{d}/count", 25)) for d in (a, b)]
    [p.start() for p in ps]
    [p.join(150) for p in ps]
    n = open(f"{b}/count").read()
    check("counting under a lock from both", n == "50", n)

if what == "lost":
    f = open(f"{a}/l", "w+", buffering=1)
    f.write("before\n")
    os.fsync(f.fileno())
    check("a lock", lock(f, fcntl.F_WRLCK))
    check("conflicts", not child(try_lock, f"{b}/l", fcntl.F_WRLCK))
    os.kill(int(sys.argv[4]), signal.SIGUSR1)
    time.sleep(1)
    r = open(f"{b}/l", "r+")
    check("free once the session has ended", lock(r, fcntl.F_WRLCK))
    # The first server finds out by any change.
    open(f"{a}/other", "w").close()
    try:
        f.write("under a lost lock\n")
        os.fsync(f.fileno())
        check("a write under the lost lock fails", False)
    except OSError as e:
        check("a write under the lost lock fails", e.errno == errno.EIO, e)
    check("and isn't written", open(f"{b}/l").read() == "before\n", repr(open(f"{b}/l").read()))
    try:
        f.close()
    except OSError:
        pass
    with open(f"{a}/again", "w") as g:
        g.write("x")
    check("the mount goes on", open(f"{b}/again").read() == "x")
    r.close()
    with open(f"{a}/l", "r+") as g:
        check("and locks again", lock(g, fcntl.F_WRLCK))

sys.exit(failed)
