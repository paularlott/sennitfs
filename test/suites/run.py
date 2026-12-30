"""Runs one test suite, inside the container, and compares what came out with the
list of what is expected to fail. Results are lines of: id, ok or FAIL, detail.

  run.py pjdfstest DIR PATTERN RESULTS
  run.py fsx DIR PATTERN RESULTS
  run.py cthon DIR PATTERN RESULTS VERSION
  run.py pynfs HOST:PORT/PATH PATTERN RESULTS
  run.py check NAME RESULTS LIST PATTERN
"""
import collections, concurrent.futures, glob, os, re, subprocess, sys, time

out = None  # the results file
short = []  # why a suite didn't run all it has


def wanted(pattern, name):
    return re.search(pattern, name) is not None


def result(id, ok, detail=""):
    out.write(f"{id}\t{'ok' if ok else 'FAIL'}\t{' '.join(detail.split())[:3000]}\n")
    out.flush()


def sh(command, cwd, limit=120, env=None):
    """Exit status and output of a shell command, the whole of it killed if too slow."""
    p = subprocess.Popen(command, shell=True, cwd=cwd, env=env, stdout=subprocess.PIPE,
                         stderr=subprocess.PIPE, start_new_session=True)
    try:
        o, e = p.communicate(timeout=limit)
        status = p.returncode
    except subprocess.TimeoutExpired:
        os.killpg(p.pid, 9)
        o, e = p.communicate()
        status = f"killed after {limit} s"
    return status, o.decode(errors="replace"), e.decode(errors="replace")


def pjdfstest(dir, pattern):
    root = "/opt/pjdfstest/tests/"
    files = [f[len(root):] for f in sorted(glob.glob(root + "*/*.t"))]
    files = [f for f in files if wanted(pattern, "pjdfstest/" + f)]
    os.makedirs(dir, exist_ok=True)

    def one(f):
        # The names the tests make are random, so they can share a folder.
        return f, sh(f"sh {root}{f}", dir)

    planned = ran = 0
    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        for f, (status, o, e) in pool.map(one, files):
            plan = re.search(r"^1\.\.(\d+)", o, re.M)
            seen = []
            for line in o.splitlines():
                m = re.match(r"(not )?ok (\d+)(.*)", line)
                if m:
                    seen.append(int(m[2]))
                    # What the suite itself knows to fail it marks as TODO.
                    result(f"pjdfstest/{f}:{m[2]}", not m[1] or "# TODO" in m[3], m[3].strip(" -"))
            n = int(plan[1]) if plan else None
            planned += n or 0
            ran += len(seen)
            # A script that stops early leaves tests out. Each of those has failed.
            for i in sorted(set(range(1, (n or 0) + 1)) - set(seen)):
                result(f"pjdfstest/{f}:{i}", False, f"not run: {(o.strip().splitlines() or [''])[-1]} {e[-200:]}")
            if n is None or len(set(seen)) != len(seen) or any(i > n for i in seen):
                short.append(f"pjdfstest/{f}: planned {n}, ran {seen[-5:]}, status {status}: {e[-200:]}")
    print(f"pjdfstest: {len(files)} files, {planned} tests planned by them, {ran} run")


def fsx(dir, pattern):
    if not wanted(pattern, "fsx"):
        return
    os.makedirs(dir, exist_ok=True)
    # Up to 8 MiB, so that it goes over several chunks; mmap is on unless -R or -W.
    end, seed, ok, log = time.time() + 60, 0, True, ""
    while ok and time.time() < end:
        seed += 1
        status, o, e = sh(f"/opt/fsx/fsx -q -N 2000 -l 8388608 -o 262144 -S {seed} {dir}/file", dir, 90)
        ok = status == 0 and "All operations completed A-OK" in o
        log = o + e
    print(f"fsx: {seed} runs of 2000 operations, seeds 1 to {seed}")
    if not ok:
        print(log[-3000:])
    result("fsx", ok, "" if ok else f"seed {seed}, status {status}: {(o + e)[:400]}")


BASIC = [f"test{i}" for i in range(1, 10)]
SPECIAL = {
    "op_unlk": "", "op_ren": "", "op_chmod": "", "dupreq": "100 testfile", "excltest": "",
    "negseek": "testfile", "rename": "100", "truncate": "", "holey": "", "nfsidem": "50 testdir",
    "rewind": "", "telldir": "", "freesp": "", "bigfile": "-s 30 bigfile.a", "bigfile2": "bigfile.b",
}
# The parts of general/runtests.wrk, each once rather than five times for its timing.
GENERAL = {
    "smallcompile": "time $CC $CFLAGS -w -o stat stat.c -lm 2>smcomp.time && ./stat smcomp.time",
    "tbl": "tbl nroff.in >nroff.tbl && test -s nroff.tbl",
    "nroff": "tbl nroff.in | nroff >nroff.out && test -s nroff.out",
    "largecompile": "$CC $CFLAGS -w -o large large.c && test -x large",
    "4largecompiles": "p=; for i in '' 1 2 3; do $CC $CFLAGS -w -o large$i large$i.c & p=\"$p $!\"; done; "
                      "for i in $p; do wait $i || exit 1; done",
    "makefile": "sh mkdummy && make -e -f makefile.tst >/dev/null && sh rmdummy",
}


def cthon(dir, pattern, version):
    src = "/opt/cthon04"
    # That this has all the tests the suite runs itself.
    theirs = set(re.findall(r"^\s*\./(test\d)\b(?!a)", open(f"{src}/basic/runtests").read(), re.M))
    assert theirs == set(BASIC), f"basic/runtests has {sorted(theirs)}"
    theirs = set(re.findall(r"^\s*(?:TMPDIR= )?\./(\w+)", open(f"{src}/special/runtests.wrk").read(), re.M))
    assert theirs - {"fstat"} == set(SPECIAL), f"special/runtests.wrk has {sorted(theirs)}"

    def group(name, tests, run, check=None):
        chosen = [t for t in tests if wanted(pattern, f"cthon/{name}/{t}")]
        if not chosen:
            return
        # Later ones use what earlier ones made, so all of the group run.
        for t in tests:
            status, o, e = run(t)
            ok = status == 0 and (check is None or check(t, o, e))
            if t in chosen:
                result(f"cthon/{name}/{t}", ok, f"status {status}: {e.strip()[-300:]} | {o.strip()[-200:]}")

    os.makedirs(dir, exist_ok=True)
    env = dict(os.environ, NFSTESTDIR=f"{dir}/basic", PATH="/usr/bin:/bin:.")
    group("basic", BASIC, lambda t: sh(f"./{t} -f", f"{src}/basic", env=env))

    def copied(part):
        d = f"{dir}/{part}"
        os.makedirs(d, exist_ok=True)
        status, o, e = sh(f"make -s -C {src}/{part} copy DESTDIR={d}", src)
        assert status == 0, f"copying {part}: {o}{e}"
        return d

    if any(wanted(pattern, f"cthon/special/{t}") for t in SPECIAL):
        d = copied("special")
        # These two say what went wrong and may still exit with 0.
        group("special", SPECIAL, lambda t: sh(f"umask 0; ./{t} {SPECIAL[t]}", d),
              lambda t, o, e: t not in ("dupreq", "nfsidem") or not e.strip())
    if any(wanted(pattern, f"cthon/general/{t}") for t in GENERAL):
        d = copied("general")
        vars = 'CC=gcc; CFLAGS="-DLINUX -DHAVE_SOCKLEN_T -DGLIBC=22 -DMMAP -DSTDARG"; export CC CFLAGS; umask 0; '
        group("general", GENERAL, lambda t: sh(vars + GENERAL[t], d))
    if version == "4":
        d = f"{dir}/lock"
        os.makedirs(d, exist_ok=True)
        group("lock", ["tlocklfs", "tlock64"], lambda t: sh(f"umask 0; {src}/lock/{t} {d}", d),
              lambda t, o, e: " 0/" in o and not re.search(r"[1-9]\d*/\d+ fail", o))


def pynfs(url, pattern):
    cwd = "/opt/pynfs/nfs4.0"
    codes = subprocess.run(["python3", "testserver.py", "--showcodes"], cwd=cwd,
                           capture_output=True, text=True, check=True).stdout.split()
    which = "all"
    if not wanted(pattern, "pynfs/"):
        chosen = [c for c in codes if wanted(pattern, "pynfs/" + c)]
        if not chosen:
            return
        which = "--rundeps " + " ".join(chosen)
    status, o, e = sh(f"python3 testserver.py {url} --maketree --showomit {which}", cwd, 240)
    seen = collections.Counter()
    lines = o.splitlines()
    for i, line in enumerate(lines):
        m = re.match(r"(\S+)\s+(st_\S+)\s+: (PASS|FAILURE|WARNING|UNSUPPORTED|OMIT|DEPENDENCY.*)", line)
        if not m:
            continue
        code, name, how = m.groups()
        seen[how] += 1
        detail = [name]
        for more in lines[i + 1:]:
            if not more.startswith(" "):
                break
            detail.append(more.strip())
        # Skipped because a test it needs failed is a failure as well: it wasn't shown to work.
        result(f"pynfs/{code}", how in ("PASS", "WARNING", "UNSUPPORTED"), f"{how} {' '.join(detail)}")
    total = re.search(r"Command line asked for (\d+) of (\d+) tests", o)
    counts = re.search(r"Of those: (\d+) Skipped, (\d+) Failed, (\d+) Warned, (\d+) Passed", o)
    if not total or not counts:
        short.append(f"pynfs did not finish, status {status}: {(o + e)[-1500:]}")
    elif int(total[1]) != sum(seen.values()):
        short.append(f"pynfs ran {total[1]} tests, {sum(seen.values())} of them were read: {dict(seen)}")
    if total and counts:
        print(f"pynfs: {total[1]} of {total[2]} tests asked for; {counts[0][10:]}")


def check(name, results, expected, pattern):
    got, broken = {}, []
    for line in open(results):
        if line.startswith("!"):
            broken.append(line[1:].strip())
            continue
        id, how, detail = line.rstrip("\n").split("\t")
        got[id] = (how == "ok", detail)
    known = {}
    if os.path.exists(expected):
        for line in open(expected):
            id = line.split("#")[0].strip()
            if id:
                known[id] = line.partition("#")[2].strip()
                assert known[id], f"{expected}: {id} has no reason"
    failed = [i for i in got if not got[i][0]]
    new = [i for i in failed if i not in known]
    passes = [i for i in known if i in got and got[i][0]]
    gone = [i for i in known if i not in got] if pattern == "" else []
    print(f"== {name}: {len(got)} run, {len(got) - len(failed)} passed, {len(failed) - len(new)} failed as listed, "
          f"{len(new)} failed, {len(passes)} listed but passed")
    for i in new:
        print(f"FAIL {i}: {got[i][1][:200]}")
    for i in passes:
        print(f"PASSED though listed {i}: {known[i]}")
    for i in gone:
        print(f"LISTED but not run {i}")
    for line in broken:
        print(f"INCOMPLETE {line}")
    if not got and pattern == "":
        print("nothing ran")
    return 1 if new or passes or gone or broken or (not got and pattern == "") else 0


if __name__ == "__main__":
    what, args = sys.argv[1], sys.argv[2:]
    if what == "check":
        sys.exit(check(*args))
    out = open(args[2], "w")
    try:
        {"pjdfstest": pjdfstest, "fsx": fsx, "cthon": cthon, "pynfs": pynfs}[what](args[0], args[1], *args[3:])
    except Exception as e:
        short.append(f"{what}: {e!r}")
    for line in short:
        out.write("! " + " ".join(line.split()) + "\n")
