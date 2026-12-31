#!/bin/sh
# Two Samba servers, each on a mount of its own, for Windows and macOS: files,
# names, locks and what one server's clients see of the other's. In one container.
#   test/samba.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-samba-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/samba.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 200 docker run --rm --privileged --cpus 4 --memory 3g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/samba.sh inside
	exit
fi
fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q coreutils procps iproute2 samba-server samba-common-tools samba-client py3-samba python3 >/dev/null
cd /data; /t/sennit key cluster >key; ip addr add 10.9.0.1/32 dev lo; ip addr add 10.9.0.2/32 dev lo; mkdir -p n1/disk
printf 'name = "n1"\ncluster_key_file = "key"\nmasters = ["n1=10.9.0.1:7000"]\ndata = "n1"\nlisten = "10.9.0.1:7000"\n[master]\n[chunks]\ndisks = ["n1/disk"]\n' >n1.toml
/t/sennit run --config n1.toml >n1.log 2>&1 &
for i in $(seq 60); do /t/sennit bucket create office --config n1.toml >/dev/null 2>&1 && break; sleep 0.5; done
adduser -D -u 3001 ann; echo ann:x | chpasswd 2>/dev/null
for i in 1 2; do
	mkdir -p /a$i /data/s$i; /t/sennit mount --config n1.toml /a$i >mount$i.log 2>&1 &
	for k in $(seq 100); do grep -q " /a$i fuse" /proc/mounts && break; sleep 0.1; done
	cat >s$i.conf <<-T
	[global]
	server role = standalone server
	bind interfaces only = yes
	interfaces = 10.9.0.$i
	smb ports = 445
	private dir = /data/s$i
	lock directory = /data/s$i
	state directory = /data/s$i
	cache directory = /data/s$i
	pid directory = /data/s$i
	ncalrpc dir = /data/s$i/rpc
	log file = /data/s$i/log
	server min protocol = SMB3
	disable netbios = yes
	load printers = no
	vfs objects = catia
	ea support = no
	store dos attributes = no
	oplocks = no
	level2 oplocks = no
	smb2 leases = no
	[office]
	path = /a$i/office
	read only = no
	T
	chown ann /a$i/office
	printf 'x\nx\n' | smbpasswd -c s$i.conf -s -a ann >/dev/null
	smbd -D -s /data/s$i.conf
done
sleep 1
c() { to=$1; shift; smbclient //10.9.0.$to/office -U ann%x -m SMB3 -c "$*" 2>&1; }
head -c 30000000 /dev/urandom >big; echo one >small
c 1 "put big Big.bin; mkdir Reports; put small Reports/One.txt" >/dev/null
is "a file goes in and is the same on the mount" "$(sha256sum </a1/office/Big.bin)" "$(sha256sum <big)"
c 2 "get Big.bin back" >/dev/null; is "the other server gives it out" "$(sha256sum <back 2>/dev/null)" "$(sha256sum <big)"
rm -f o; c 2 "get reports/ONE.TXT o" >/dev/null; is "names are found whatever their case" "$(cat o 2>/dev/null)" one
is "its owner is who signed in" "$(stat -c %u /a2/office/Big.bin)" 3001
c 1 "rename Reports/One.txt Reports/Two.txt" || true; is "a new name is seen at the other server" "$(c 2 'ls Reports/*' | grep -oE 'Two.txt|One.txt' | tr '\n' ' ')" "Two.txt "
echo changed >/a2/office/Reports/Two.txt; sync /a2/office/Reports/Two.txt; rm -f o; c 1 "get Reports/Two.txt o" >/dev/null; is "a change on a Linux mount is seen" "$(cat o)" changed
c 1 "del Big.bin" >/dev/null; is "deleted is deleted" "$(ls /a2/office)" Reports
cat >lock.py <<'P'
import sys
from samba import NTSTATUSError, credentials
from samba.param import LoadParm
from samba.samba3 import libsmb_samba_internal as libsmb, param as s3
def connect(n):
    lp = s3.get_context(); lp.load("/data/s1.conf"); c = credentials.Credentials(); c.guess(lp); c.set_username("ann"); c.set_password("x")
    return libsmb.Conn(f"10.9.0.{n}", "office", lp=lp, creds=c)
a, b = connect(1), connect(2)
R, W = 0x120089, 0x120116
def ok(what, yes): print(("ok " if yes else "FAIL ") + what)
f = a.create("Reports\\Two.txt", DesiredAccess=R | W, ShareAccess=7); a.write(f, b"over smb", 0)
a.close(f)
g = b.create("Reports\\Two.txt", DesiredAccess=R | W, ShareAccess=7)
ok("a change is seen at the other server once the file is closed", b.read(g, 0, 8) == b"over smb")
x = b.create("Reports\\a:b" .replace(":", "\uf022"), DesiredAccess=R | W, ShareAccess=7, CreateDisposition=2); b.close(x)
b.close(g)
def refused(fn):
    try: fn()
    except NTSTATUSError as e: return e.args[1]
f = a.create("Reports\\Two.txt", DesiredAccess=R | W, ShareAccess=0)
ok("opened for itself alone, the same server refuses others", refused(lambda: connect(1).create("Reports\\Two.txt", DesiredAccess=R | W, ShareAccess=7)))
print("--- the other server:", refused(lambda: b.create("Reports\\Two.txt", DesiredAccess=R | W, ShareAccess=7)) or "does not refuse, as it knows nothing of who has it open")
P
PYTHONPATH= python3 lock.py 2>&1 | tail -6 | tee lock.out; ! grep -q "FAIL\|Error" lock.out || fails=1
ls /a1/office/Reports
n=$(date +%s%N); mkdir many; for i in $(seq 1000); do echo $i >many/$i; done; n=$(date +%s%N); c 1 "recurse; prompt; mput many" >/dev/null; echo "1,000 small files through Samba in $((($(date +%s%N) - n) / 1000000)) ms, $(ls /a2/office/many | wc -l) there"
exit $fails
