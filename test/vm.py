# The inside of test/vm.sh.
import json, os, re, shutil, signal, socket, subprocess, sys, threading, time
STEPS = "boot trim locks killed failover restart snapshot clone migrate".split()
MOST = 8 # seconds that a guest may wait when a machine dies
SECS, RUNS = int(os.environ["SECS"]), int(os.environ["RUNS"])
fails = 0
def ok(what, good, more=""):
    global fails
    print(("ok " if good else "FAIL ") + what + (f": {more}" if more and (not good or isinstance(more, str)) else ""), flush=True)
    fails += not good
def sh(cmd, fail=True):
    p = subprocess.run(cmd, shell=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    if fail and p.returncode: raise Exception(f"{cmd}: {p.stdout}")
    return p.stdout
def until(what, fn, most=60):
    end = time.time() + most
    while not (r := fn()):
        if time.time() > end: raise Exception(f"{what}: not in {most} s")
        time.sleep(.1)
    return r

# ---- the cluster
os.chdir("/data")
procs = {}
def start(n):
    procs[n] = subprocess.Popen(["/t/sennit", "run", "--config", n + ".toml"], stdout=open(n + ".log", "a"), stderr=subprocess.STDOUT)
def kill(n, sig=signal.SIGKILL): procs[n].send_signal(sig); procs[n].wait()
def s(cmd, fail=True): return sh(f"timeout 20 /t/sennit {cmd} --config m1.toml", fail)
def healthy():
    st = s("status", False)
    return len(re.findall(r" (?:active|following) ", st)) == 3 and len(re.findall(r" up ", st)) == 3 and re.search(r"too few\D*0\b", st)
def active(): return until("an active master", lambda: re.search(r"^(m\d).* active ", s("status", False), re.M)).group(1)
def cluster():
    sh("/t/sennit key cluster >key")
    ms = ", ".join(f'"m{i}=10.9.0.{i}:7000"' for i in (1, 2, 3))
    for i in (1, 2, 3):
        for n, port, role in ("m", 7000, "[master]\nscan_every = \"3s\"\ndelete_wait = \"5s\"\nunused_time = \"5s\""), ("c", 7010, f'[chunks]\ndisks = ["c{i}/disk"]'):
            os.makedirs(f"{n}{i}/disk", exist_ok=True)
            open(f"{n}{i}.toml", "w").write(f'name = "{n}{i}"\ncluster_key_file = "key"\nmasters = [{ms}]\ndata = "{n}{i}"\nlisten = "10.9.0.{i}:{port}"\n{role}\n')
            start(f"{n}{i}")
    until("the cluster", healthy)
    s("bucket create vms")
def mounted(at): return f" {at} fuse" in open("/proc/mounts").read()
def mount(at, *flags):
    os.makedirs(at, exist_ok=True)
    procs[at] = subprocess.Popen(["/t/sennit", "mount", "--config", "m1.toml", "--path", "vms", *flags, at], stdout=open(f"mount{at.replace('/', '-')}.log", "a"), stderr=subprocess.STDOUT, env=dict(os.environ, SENNIT_TIMES=f"/data/times{at.replace('/', '-')}"))
    until(f"mount {at}", lambda: mounted(at) or procs[at].poll() is not None and sys.exit("the mount ended"))

# ---- guests
QEMU = "qemu-system-" + os.uname().machine
def image():
    if os.path.exists("root.img"): return
    sh("mkdir -p guest/etc/apk && cp -r /etc/apk/keys /etc/apk/repositories guest/etc/apk/ && apk add -q --root guest --initdb alpine-baselayout busybox python3 sqlite-libs fio e2fsprogs util-linux-misc")
    shutil.copy("/t/vm-guest.py", "guest/agent.py")
    open("guest/agent", "w").write("#!/bin/sh\nmount -t proc proc /proc 2>/dev/null\nexec /usr/bin/python3 /agent.py >/dev/console 2>&1\n"); os.chmod("guest/agent", 0o755)
    sh("mkdir -p guest/w guest/proc guest/sys guest/dev guest/tmp && truncate -s 2G root.img && mkfs.ext4 -q -F -d guest root.img")
class Guest:
    n = 0
    def __init__(g, path, fmt="raw", cache="none", aio="native", disks=(), incoming=None, more=()):
        Guest.n += 1
        g.name, g.path, g.fmt, g.how = f"g{Guest.n}", path, fmt, f"{fmt}, cache={cache}, aio={aio}"
        g.dir = f"/data/run/{g.name}"; os.makedirs(g.dir)
        g.synced = {"s": {}, "r": 0, "f": set()}
        cmd = [QEMU, "-accel", "kvm", "-cpu", "host", "-smp", "4", "-m", "768", "-display", "none", "-nodefaults", "-no-reboot", "-kernel", "/boot/vmlinuz-virt", "-initrd", "/boot/initramfs-virt",
            "-append", "root=/dev/vda rootfstype=ext4 modules=ext4,virtio_blk console=ttyS0 quiet init=/agent panic=1", "-serial", f"file:{g.dir}/console",
            "-serial", f"unix:{g.dir}/control,server=on,wait=off", "-serial", f"unix:{g.dir}/acks,server=on,wait=off", "-qmp", f"unix:{g.dir}/qmp,server=on,wait=off"]
        for x in [f"file={path},format={fmt},cache={cache},aio={aio}", *disks]: cmd += ["-drive", x + ",if=virtio,discard=unmap"]
        if incoming: cmd += ["-incoming", incoming]
        g.p = subprocess.Popen(cmd + list(more), stdout=open(f"{g.dir}/out", "w"), stderr=subprocess.STDOUT)
        def there():
            if g.p.poll() is not None: raise Exception("qemu ended: " + open(f"{g.dir}/out").read())
            return os.path.exists(f"{g.dir}/qmp")
        until("qemu", there)
        time.sleep(.1)
        g.control, g.acks = g.connect("control"), g.connect("acks")
        g.buf = b""; g.q = None
        threading.Thread(target=g.listen, daemon=True).start()
        if not incoming: g.up()
    def connect(g, what):
        c = socket.socket(socket.AF_UNIX); until(what, lambda: c.connect_ex(f"{g.dir}/{what}") == 0, 10); return c
    def listen(g):
        buf = b""
        while True:
            try: b = g.acks.recv(65536)
            except OSError: return
            if not b: return
            buf += b
            *l, buf = buf.split(b"\n")
            for x in l:
                x = x.split()
                if len(x) < 3 or sum(map(len, x[:-1])) != int(x[-1]): continue # a part of one, as it was moved to another qemu
                if x[0] == b"s": g.synced["s"][int(x[1])] = int(x[2])
                elif x[0] == b"r": g.synced["r"] = int(x[1])
                else: g.synced["f"].add(int(x[1]))
    def answer(g, most):
        g.control.settimeout(most)
        while b"\n" not in g.buf:
            b = g.control.recv(65536)
            if not b: raise Exception("qemu is gone: " + open(f"{g.dir}/out").read())
            g.buf += b
        l, g.buf = g.buf.split(b"\n", 1); return json.loads(l)
    def up(g):
        try: g.answer(60)
        except Exception as e: raise Exception(f"the guest doesn't start: {e!r}\n" + open(f"{g.dir}/console", errors="replace").read()[-1500:])
    def do(g, what, most=120, **r):
        g.control.sendall(json.dumps(dict(r, do=what)).encode() + b"\n"); a = g.answer(most)
        if "failed" in a: raise Exception(a["failed"])
        return a["ok"]
    def sh(g, cmd, most=120):
        rc, out = g.do("sh", most, sh=cmd)
        if rc: raise Exception(f"in the guest: {cmd}: {out}")
        return out
    def qmp(g, what, **args):
        if not g.q:
            g.q = g.connect("qmp").makefile("rw"); g.q.readline(); g.qmp("qmp_capabilities")
        g.q.write(json.dumps({"execute": what, "arguments": args}) + "\n"); g.q.flush()
        while "event" in (a := json.loads(g.q.readline())): pass
        if "error" in a: raise Exception(a["error"]["desc"])
        return a["return"]
    def write(g): # goes on with higher numbers than any before
        Guest.n += 1; g.do("write", first=Guest.n * 1_000_000)
    def off(g):
        try: g.do("off", 30)
        except Exception: pass
        g.p.wait(30)
    def kill(g): g.p.kill(); g.p.wait()
    def missing(g, of): # what is wrong in this one of what another had synced
        x = of.synced; return g.do("check", slots=sorted(x["s"].items()), rows=x["r"], files=sorted(x["f"]))
def fsck(path, fmt="raw"):
    if fmt != "raw":
        p = subprocess.run(["qemu-img", "check", path], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        if p.returncode not in (0, 3): return p.stdout # 3: some room is lost, which is no harm
        sh(f"qemu-img convert -O raw {path} /data/fsck.img"); path = "/data/fsck.img"
    p = subprocess.run(["e2fsck", "-fn", path], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    return "" if p.returncode == 0 else p.stdout[-800:]
def new(path, fmt="raw"):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    sh(f"qemu-img convert -O {fmt} {'-o preallocation=metadata' if fmt == 'qcow2' else ''} root.img {path}")
    return path
def sound(what, path, fmt, was, **how): # boots what is there again and looks
    g = Guest(path, fmt, **how)
    bad = g.missing(was); x = was.synced
    ok(f"{what}: all that was synced is there ({len(x['s'])} blocks of 4 KB, {x['r']} rows, {len(x['f'])} files)", not bad, bad[:5])
    g.off(); bad = fsck(path, fmt); ok(f"{what}: the file system is sound", not bad, bad)
def ended(what, r, most=None):
    ok(f"{what}: no errors in the guest", not r["errors"] and not r["kernel"], [r["errors"], r["kernel"]])
    x = max(r["slow"].values())
    print(f"{'ok' if most is None or x <= most else 'FAIL'} {what}: the longest wait was {x:.2f} s ({', '.join(f'{k} {v:.2f}' for k, v in sorted(r['slow'].items()))}), of {r['count']}", flush=True)
    if most is not None: ok_count(x <= most)
def ok_count(good):
    global fails; fails += not good

# ---- the steps
def boot():
    for fmt, cache, aio in ("raw", "none", "native"), ("raw", "none", "threads"), ("raw", "none", "io_uring"), ("raw", "writeback", "threads"), ("qcow2", "none", "native"), ("qcow2", "none", "threads"), ("qcow2", "none", "io_uring"), ("qcow2", "writeback", "threads"):
        path = new(f"/a/boot/{fmt}.img", fmt)
        try: g = Guest(path, fmt, cache, aio)
        except Exception as e: ok(f"boots: {fmt}, cache={cache}, aio={aio}", False, e); continue
        g.write(); time.sleep(3); r = g.do("stop")
        ended(f"boots and writes: {g.how}", r); g.off()
        sound(g.how, path, fmt, g, cache=cache, aio=aio)

def used(): # MB on all disks, as the chunk servers say
    return sum(float(n) * {"KiB": 1 / 1024, "MiB": 1, "GiB": 1024}.get(u, 0) for n, u in re.findall(r" up .*?% +([\d.]+) (\w+) ", s("status")))
def trim():
    direct()
    for fmt in "raw", "qcow2":
        path = new(f"/a/trim/{fmt}.img", fmt); g = Guest(path, fmt)
        before = used(); g.sh("mkdir -p /w; dd if=/dev/urandom of=/w/t bs=1M count=300 2>&1; sync"); time.sleep(5); full = used()
        g.sh("rm /w/t; sync"); t = time.time(); g.sh("fstrim -v /"); t = time.time() - t
        def less(): time.sleep(1); return used() < before + 150
        try: until("room", less, 60); good = True
        except Exception: good = False
        ok(f"{fmt}: fstrim gives room back", good, f"{before:.0f} MB on the disks before, {full:.0f} with 300 MB in the guest, {used():.0f} after it was removed; fstrim took {t:.2f} s")
        g.write(); time.sleep(1)
        for _ in range(8): g.sh("fstrim /"); time.sleep(.3)
        ended(f"{fmt}: fstrim while it writes", g.do("stop")); g.kill(); sound(f"{fmt} after fstrim and kill -9 of qemu", path, fmt, g)
def direct(): # the calls that qemu makes, on a file, against a model
    import ctypes, mmap, random
    c = ctypes.CDLL(None, use_errno=True); KEEP, PUNCH, ZERO = 1, 2, 16
    def fallocate(fd, mode, off, n):
        if c.fallocate(fd, mode, ctypes.c_int64(off), ctypes.c_int64(n)): raise OSError(ctypes.get_errno(), "fallocate")
    size, mb = 5 << 20, 1 << 20; want = bytearray(os.urandom(size)); path = "/a/direct"
    open(path, "wb").write(want); fd, un = os.open(path, os.O_RDWR), os.open(path, os.O_RDWR | os.O_DIRECT)
    m = mmap.mmap(-1, size)
    def past(f): # what a read past the kernel's cache finds
        os.preadv(f, [m], 0); return m[:size]
    bad = 0
    for n in range(300):
        off = random.randrange(size // 4096) * 4096; k = min(size - off, random.choice((4096, 65536, mb, 2 * mb))); what = random.randrange(5)
        if what == 0: b = os.urandom(k); os.pwrite(fd, b, off); want[off:off + k] = b
        elif what == 1: b = os.urandom(k); m[:k] = b; os.pwritev(un, [memoryview(m)[:k]], off); want[off:off + k] = b
        elif what == 2: os.fdatasync(un)
        else:
            off += random.randrange(4096); k = min(size - off, k); fallocate(fd, PUNCH | KEEP if what == 3 else ZERO, off, k); want[off:off + k] = bytes(k)
        if n % 10 == 0: bad += past(un) != want or os.pread(fd, size, 0) != want
    os.fsync(fd); other = os.open(path.replace("/a", "/b"), os.O_RDONLY | os.O_DIRECT)
    ok("holes, zeros and writes past the kernel's cache, and read on both mounts", not bad and past(other) == want)
    fallocate(fd, ZERO, size - 5, 105); fallocate(fd, PUNCH | KEEP, size, mb)
    ok("zeros can make a file longer, and holes don't", os.fstat(fd).st_size == size + 100 and os.pread(fd, 105, size - 5) == bytes(105))
    try: fallocate(fd, 0, 0, mb); x = "it said yes"
    except OSError as e: x = os.strerror(e.errno)
    ok("room can't be set aside, and that is said", x == "Not supported" or "supported" in x, x)
    sh("echo 3 >/proc/sys/vm/drop_caches"); past(un); kept = int(sh(f"fincore -nb -o RES {path}")); os.pread(fd, size, 0)
    ok("a read with O_DIRECT leaves nothing in the kernel's cache", kept == 0 and int(sh(f"fincore -nb -o RES {path}")) > 0, f"{kept} bytes")
    for f in fd, un, other: os.close(f)
def refused(path, fmt="raw"):
    p = subprocess.run([QEMU, "-display", "none", "-nodefaults", "-S", "-drive", f"file={path},format={fmt},if=virtio,cache=none"], capture_output=True, text=True, timeout=5)
    return p.stderr
def locks():
    path = new("/a/locks/raw.img"); g = Guest(path)
    for at in "/a", "/b":
        try: x = refused(f"{at}/locks/raw.img")
        except subprocess.TimeoutExpired: x = "it opened it"
        ok(f"a second qemu on {at} is refused", "lock" in x, x.strip().splitlines()[0].split(": ")[-1])
    ok("the guest goes on", g.sh("echo yes >/w/x && sync && cat /w/x") == "yes\n")
    g.kill(); t = time.time()
    x = opens("/b/locks/raw.img"); ok("after kill -9 of qemu another opens it", x < 5, f"after {x:.1f} s")
def opens(path, fmt="raw", most=120): # how long until its lock is free
    t = time.time()
    def free():
        try: return "lock" not in refused(path, fmt)
        except subprocess.TimeoutExpired as e: return True
    until("the lock", free, most); return max(time.time() - t - 5, 0) # refused waits so long for one that doesn't end
def killed():
    for fmt in "raw", "qcow2":
        for n in 1, 2:
            path = new(f"/a/killed/{fmt}{n}.img", fmt); g = Guest(path, fmt); g.write(); time.sleep(3 + n); g.kill()
            sound(f"{fmt}, qemu killed", path, fmt, g)
            path = new(f"/a/killed/{fmt}{n}m.img", fmt); g = Guest(path, fmt); g.write(); time.sleep(3 + n)
            kill("/a"); g.kill(); sh("umount -l /a"); there = path.replace("/a/", "/b/")
            x = opens(there, fmt); print(f"it can be opened on another machine after {x:.0f} s", flush=True)
            sound(f"{fmt}, the mount killed, on another mount", there, fmt, g); mount("/a")
def failover():
    for fmt in "raw", "qcow2":
        path = new(f"/a/failover/{fmt}.img", fmt); g = Guest(path, fmt); g.write(); time.sleep(3); g.do("slow")
        m = active(); kill(m); time.sleep(10); x = g.do("slow"); print(f"{fmt}: with the active master killed the longest waits were", {k: round(v, 2) for k, v in x.items()}); start(m); until("healthy", healthy)
        for c in "c1", "c2", "c3":
            g.do("slow"); kill(c); time.sleep(6); x = g.do("slow"); print(f"{fmt}: with chunk server {c} killed", {k: round(v, 2) for k, v in x.items()}); start(c); until("healthy", healthy)
        m = active(); l = [m, "c" + m[1]]; g.do("slow")
        for n in l: procs[n].send_signal(signal.SIGSTOP) # as if the machine lost power: nobody answers, and nobody says so
        time.sleep(15); x = g.do("slow"); print(f"{fmt}: with the machine of the active master frozen", {k: round(v, 2) for k, v in x.items()})
        for n in l: procs[n].send_signal(signal.SIGCONT)
        until("healthy", healthy); time.sleep(2); r = g.do("stop"); r["slow"] = {k: max(v, x.get(k, 0)) for k, v in r["slow"].items()}
        ended(f"{fmt}: masters and chunk servers killed", r, MOST); g.off(); sound(f"{fmt} after that", path, fmt, g)
def restart():
    path = new("/a/restart/raw.img"); g = Guest(path); g.write(); time.sleep(3); g.do("slow")
    for i in 1, 2, 3:
        for n in f"m{i}", f"c{i}": procs[n].send_signal(signal.SIGTERM)
        for n in f"m{i}", f"c{i}": procs[n].wait(); start(n)
        time.sleep(1); until("healthy", healthy); time.sleep(3)
    ended("all three machines restarted one after another", g.do("stop"), 2); g.off(); sound("after that", path, "raw", g)
def copied(g):
    class Was: synced = {"s": dict(g.synced["s"]), "r": g.synced["r"], "f": set(g.synced["f"])}
    return Was
def snapshot():
    for fmt in "raw", "qcow2":
        path = new(f"/a/live{fmt}/disk.img", fmt); g = Guest(path, fmt); g.write(); time.sleep(5)
        was = copied(g); t = time.time(); s(f"snapshot create vms {fmt}1"); t = time.time() - t; time.sleep(3)
        ended(f"{fmt}: a snapshot while the guest writes, which took {t:.2f} s", g.do("stop"), 2)
        s(f"clone vms:.snapshots/{fmt}1/live{fmt} vms:back{fmt}")
        sound(f"{fmt} from the snapshot", f"/a/back{fmt}/disk.img", fmt, was); g.off(); sound(f"{fmt} it was taken of", path, fmt, g)
def clone():
    for fmt in "raw", "qcow2":
        path = new(f"/a/template{fmt}/disk.img", fmt); sh("sync"); sum = sh(f"md5sum <{path}")
        t = time.time(); s(f"clone vms:template{fmt} vms:one{fmt}"); a = time.time() - t
        t = time.time(); sh(f"/t/sennit clone /a/template{fmt} /a/two{fmt}"); b = time.time() - t
        t = time.time(); l = [Guest(f"/a/{n}{fmt}/disk.img", fmt) for n in ("one", "two")]
        ok(f"{fmt}: two guests from a template", True, f"clones took {a:.2f} s by the cluster and {b:.2f} s on the mount, both guests were up {time.time() - t:.1f} s later")
        for g in l: g.write()
        time.sleep(3); was = copied(l[0]); t = time.time(); s(f"clone vms:one{fmt} vms:three{fmt}"); print(f"a clone of a running one took {time.time() - t:.2f} s"); time.sleep(1)
        for g in l: ended(f"{fmt}: a clone", g.do("stop")); g.off(); sound(f"{fmt}: a clone", g.path, fmt, g)
        sound(f"{fmt}: the clone of a running one", f"/a/three{fmt}/disk.img", fmt, was)
        ok(f"{fmt}: the template is as it was", sh(f"md5sum <{path}") == sum)
def migrate():
    for fmt in "raw", "qcow2":
        new(f"/a/move/{fmt}.img", fmt); g = Guest(f"/a/move/{fmt}.img", fmt); g.write(); time.sleep(3)
        for n, at in enumerate(("/b", "/a", "/b")):
            where = f"unix:/data/run/{fmt}{n}"; to = Guest(f"{at}/move/{fmt}.img", fmt, incoming=where); until("the other qemu", lambda: os.path.exists(where[5:]) or to.p.poll() is not None, 20)
            g.do("slow"); g.qmp("migrate", uri=where); t = time.time()
            def through():
                x = g.qmp("query-migrate")
                if x["status"] in ("failed", "cancelled"): raise Exception(f"{x} {open(g.dir + '/out').read()} {open(to.dir + '/out').read()}")
                return x["status"] == "completed" and x
            x = until("migration", through, 60); g.qmp("quit"); g.p.wait(10)
            to.synced["f"] |= g.synced["f"]; to.synced["s"].update({a: b for a, b in g.synced["s"].items() if b > to.synced["s"].get(a, 0)})
            to.synced["r"] = max(to.synced["r"], g.synced["r"]); g = to; time.sleep(3); w = g.do("slow")
            ok(f"{fmt}: moved to {at} while it writes", True, f"in {time.time() - t - 3:.1f} s, stopped for {x['downtime']} ms, the longest waits {({k: round(v, 2) for k, v in w.items()})}")
        ended(f"{fmt}: moved three times", g.do("stop"), 3); g.kill(); sound(f"{fmt}: after that and kill -9 of qemu", g.path, fmt, g)

JOBS = (("4 KB random reads, 1 at a time", "reads a second", "--rw=randread --bs=4k --iodepth=1"),
    ("4 KB random reads, 16 at once", "reads a second", "--rw=randread --bs=4k --iodepth=16"),
    ("4 KB random writes, each synced", "writes a second", "--rw=randwrite --bs=4k --iodepth=1 --fsync=1"),
    ("70% reads, 30% writes of 4 KB, 1 at a time", "a second", "--rw=randrw --rwmixread=70 --bs=4k --iodepth=1 --fsync=32"),
    ("70% reads, 30% writes of 4 KB, 16 at once", "a second", "--rw=randrw --rwmixread=70 --bs=4k --iodepth=16 --fsync=32"),
    ("reads of 1 MB in order, 4 at once", "MB/s", "--rw=read --bs=1m --iodepth=4"),
    ("writes of 1 MB in order, 4 at once", "MB/s", "--rw=write --bs=1m --iodepth=4 --end_fsync=1"))
def run(sh, file, unit, job, secs, size="1g"): # sh runs it here or in a guest
    sh("sync; echo 3 >/proc/sys/vm/drop_caches")
    out = sh(f"fio --name=x --filename={file} --size={size} --direct=1 --ioengine=libaio --time_based --runtime={secs} --output-format=json {job}")
    j = json.loads(out[out.index("{"):])["jobs"][0]
    return sum(j[k]["bw_bytes"] / 1e6 if unit == "MB/s" else j[k]["iops"] for k in ("read", "write"))
def table(rows, names):
    print("| | Unit | " + " | ".join(names) + " |\n|" + " --- |" * (2 + len(names)))
    for what, unit, got in rows: print(f"| {what} | {unit}, higher is better | " + " | ".join(", ".join(f"{x:,.0f}" for x in got[n]) for n in names) + " |")
def fio(more=()):
    disks = {}
    for where, at in ("SennitFS", "/a/fio"), ("local disk", "/data/local"):
        for fmt in "raw", "qcow2":
            os.makedirs(at, exist_ok=True); path = f"{at}/{fmt}.img"
            sh(f"qemu-img create -f {fmt} {'-o preallocation=metadata' if fmt == 'qcow2' else ''} {path} 1G")
            disks[f"{fmt}, {where}"] = f"file={path},format={fmt},cache=none,aio=native"
    disks.update(more); names = list(disks)
    g = Guest(new("/data/local/root.img"), disks=disks.values())
    of = {n: "/dev/vd" + "bcdefghij"[k] for k, n in enumerate(names)}
    for n in names: g.sh(f"fio --name=x --filename={of[n]} --rw=write --bs=1m --size=1g --direct=1 --ioengine=libaio --iodepth=4 --end_fsync=1")
    # A chunk server reads all of a chunk before the first 4 KB of it. That is measured by itself: see fuse.
    for n in names: run(g.sh, of[n], "", "--rw=randread --bs=4k --iodepth=16", 5)
    rows = [(what, unit, {n: [] for n in names}) for what, unit, _ in JOBS]
    for _ in range(RUNS):
        for (what, unit, job), (_, _, got) in zip(JOBS, rows):
            for n in names: got[n].append(run(g.sh, of[n], unit, job, SECS))
    table(rows, names); g.off(); return rows
def times(at="/a"): # what took how long since it was asked last
    f = f"times{at.replace('/', '-')}"
    if os.path.exists(f): os.remove(f)
    procs[at].send_signal(signal.SIGUSR1); until(f, lambda: os.path.exists(f), 5); time.sleep(.1); return open(f).read()
def fuse():
    os.makedirs("/a/fuse", exist_ok=True)
    for name, mb in ("small", 48), ("large", 1024): sh(f"fio --name=x --filename=/a/fuse/{name} --rw=write --bs=1m --size={mb}m --end_fsync=1")
    for what, name, mb in ("a file wholly in the mount's memory", "small", 48), ("a file of 1 GB, most from chunk servers", "large", 1024):
        sh(f"sync; echo 3 >/proc/sys/vm/drop_caches; dd if=/a/fuse/{name} of=/dev/null bs=1M 2>&1; echo 3 >/proc/sys/vm/drop_caches")
        for depth in 1, 16:
            for _ in range(RUNS):
                times(); n = run(sh, f"/a/fuse/{name}", "", f"--rw=randread --bs=4k --iodepth={depth}", SECS, f"{mb}m")
                x = re.search(r"fuse read +(\d+) +([\d.]+) us", times())
                print(f"{what}, 4 KB, {depth} at once: {n:,.0f} a second, {depth * 1e6 / n:.0f} us each, of which the mount's program took {x[2]}", flush=True)

def main():
    image(); cluster(); mount("/a"); mount("/b")
    steps = sys.argv[1:] or STEPS
    for step in steps:
        print("==", step, flush=True)
        try: globals()[step]()
        except Exception as e:
            import traceback; traceback.print_exc(); ok(step, False, repr(e))
        for p in subprocess.run(["pkill", "-9", "qemu"], stdout=subprocess.DEVNULL),: pass
    if fails: print(sh("grep -hE 'WARN|ERROR' *.log | cut -c1-220 | tail -30", False))
    print("PASSED" if not fails else f"{fails} FAILED")
    sys.exit(fails > 0)
if __name__ == "__main__": main()
