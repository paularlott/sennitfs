#!/bin/sh
# Test suites on SennitFS's NFS server, in a container with a whole cluster: the
# Connectathon tests and pjdfstest through Linux's client, and for 4 also pynfs's
# NFSv4.0 server tests against the server itself. All at once, each in a folder
# of its own. The tests of pynfs that stop because SennitFS refuses share denies run
# again in pynfs-nodeny, a copy that sends none. What is expected to fail is in test/suites/*-nfsN.txt and pynfs*.txt.
#   test/nfs-suites.sh 3|4 [pattern]    only tests whose name matches, such as
#                                       cthon/basic, pjdfstest/link or pynfs/LOCK
set -eu
if [ "${1:-}" != inside ]; then
	case "${1:-}" in 3 | 4) ;; *) echo "usage: $0 3|4 [pattern]" >&2; exit 2 ;; esac
	cd "$(dirname "$0")/.."
	. test/suites/host.sh
	in_container nfs$1 nfs-suites.sh "$1" "${2:-}"
	exit
fi

v=$2 pattern=$3
cd /data
/t/sennit dev --dir /data/dev --s3 0 --nfs 1 >/out/dev.out 2>&1 &
for i in $(seq 100); do grep -q "is running" /out/dev.out && break; sleep 0.3; done
grep -q "is running" /out/dev.out || { cat /out/dev.out; exit 1; }
if [ $v = 3 ]; then o=vers=3,nolock,mountport=7795,mountproto=tcp; else o=vers=4.0; fi
mkdir /mnt/s
timeout 20 mount -t nfs -o $o,proto=tcp,port=7795,hard 127.0.0.1:/demo /mnt/s
chmod 755 /mnt/s

suites="cthon-nfs$v pjdfstest-nfs$v"
python3 /t/run.py cthon /mnt/s/cthon "$pattern" /out/cthon-nfs$v.tsv $v &
pids=$!
python3 /t/run.py pjdfstest /mnt/s/pjdfstest "$pattern" /out/pjdfstest-nfs$v.tsv &
pids="$pids $!"
if [ $v = 4 ]; then
	suites="$suites pynfs pynfs-nodeny"
	python3 /t/run.py pynfs 127.0.0.1:7795/demo/pynfs "$pattern" /out/pynfs.tsv &
	pids="$pids $!"
	python3 /t/run.py pynfs-nodeny 127.0.0.1:7795/demo/pynfs-nodeny "$pattern" /out/pynfs-nodeny.tsv /t/pynfs.txt &
	pids="$pids $!"
fi
wait $pids
status=0
for s in $suites; do
	python3 /t/run.py check $s /out/$s.tsv /t/$s.txt "$pattern" || status=1
done
cat /out/*.tsv 2>/dev/null | grep -q . || { echo "no test ran: does anything match '$pattern'?"; status=1; }
cp /data/dev/*.log /out/
[ $status = 0 ] && echo "PASSED NFSv$v" || echo "FAILED NFSv$v"
exit $status
