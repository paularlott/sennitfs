#!/bin/sh
# POSIX behaviour of a mount: pjdfstest and, for a minute with mmap, fsx, on
# `sennit mount` of a whole cluster in a container of its own. What is expected
# to fail is in test/suites/pjdfstest-fuse.txt and fsx-fuse.txt.
#   test/posix.sh [pattern]    only tests whose name matches, such as link or fsx
# SUITES_ON=tmpfs runs them on tmpfs instead, to tell what the environment does.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	. test/suites/host.sh
	in_container posix posix.sh "${1:-}"
	exit
fi

pattern=$2
cd /data
mkdir /mnt/s
if [ "$SUITES_ON" = tmpfs ]; then
	mount -t tmpfs tmpfs /mnt/s
else
	/t/sennit dev --dir /data/dev --s3 0 --nfs 0 >/out/dev.out 2>&1 &
	for i in $(seq 100); do grep -q "is running" /out/dev.out && break; sleep 0.3; done
	grep -q "is running" /out/dev.out || { cat /out/dev.out; exit 1; }
	/t/sennit mount --config /data/dev/m1.toml --path demo /mnt/s 2>/out/mount.log &
	for i in $(seq 100); do grep -q " /mnt/s fuse" /proc/mounts && break; sleep 0.1; done
	grep -q " /mnt/s fuse" /proc/mounts || { cat /out/mount.log; exit 1; }
fi
chmod 755 /mnt/s

python3 /t/run.py pjdfstest /mnt/s/pjdfstest "$pattern" /out/pjdfstest-fuse.tsv &
a=$!
python3 /t/run.py fsx /mnt/s/fsx "$pattern" /out/fsx-fuse.tsv &
wait $a $!
status=0
for s in pjdfstest-fuse fsx-fuse; do
	python3 /t/run.py check $s /out/$s.tsv /t/$s.txt "$pattern" || status=1
done
cat /out/*.tsv 2>/dev/null | grep -q . || { echo "no test ran: does anything match '$pattern'?"; status=1; }
[ -z "$SUITES_ON" ] || echo "note on $SUITES_ON, so the lists of what SennitFS fails don't apply"
cp /data/dev/*.log /out/ 2>/dev/null || true
[ $status = 0 ] && echo PASSED || echo FAILED
exit $status
