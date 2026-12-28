#!/bin/sh
# One suite, inside the container. See run.sh.
suite=$1
fails=0
ok() { echo "ok $1"; }
bad() { echo "FAIL $1"; fails=$((fails + 1)); }
# is WHAT GOT WANT
is() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi; }
# does WHAT COMMAND...: it succeeds. fails WHAT COMMAND...: it doesn't.
does() { w=$1; shift; if "$@"; then ok "$w"; else bad "$w ($*)"; fi; }
fails() { w=$1; shift; if "$@" 2>/dev/null; then bad "$w: succeeded ($*)"; else ok "$w"; fi; }

apk add -q nfs-utils fio git python3 coreutils tar setpriv || exit 1
case $suite in *f | drafts) v=fuse ;; *3) v=3 ;; *) v=4 ;; esac
/t/linuxtest $v >/tmp/server.log 2>&1 &
server=$!
for i in $(seq 100); do grep -q ready /tmp/server.log && break; sleep 0.1; done

m() { # version port what where
	[ $1 != fuse ] || return 0 # done
	if [ $1 = 3 ]; then o=vers=3,nolock,mountport=$2,proto=tcp,mountproto=tcp; else o=vers=4.0,proto=tcp; fi
	mkdir -p $4
	timeout 20 mount -t nfs -o $o,port=$2,nosharecache,hard$opts 127.0.0.1:$3 $4 || { echo "FAIL mount $*"; cat /tmp/server.log; exit 1; }
}
# Linux keeps attributes for 3 to 60 s, whatever the server does. The basic
# suites have it keep them for 1 s, and wait for that where a name or an
# attribute is looked at that the other mount changed.
case $suite in basic*|users*) opts=,actimeo=1 ;; esac
settle() { sleep 1.2; }
trap 'umount -f -l /a /b /root1 2>/dev/null' EXIT
m $v 20491 /files /a
m $v 20492 /files /b

# users is about what ordinary users may do. Whether a change was refused is
# judged by the file, not by what the command says.
users() {
	as() { id=$1; shift; setpriv --reuid $id --regid $id --clear-groups "$@"; }
	mkdir -m 755 /a/rootdir
	for f in read write creat append trunc chmod chown chgrp touch rm mv cut; do echo r >/a/rootdir/$f; chmod 644 /a/rootdir/$f; done
	chmod 600 /a/rootdir/read; touch -d @1000000000 /a/rootdir/touch
	mkdir /a/rootdir/sub; mkdir -m 700 /a/private; echo secret >/a/private/f; chmod 644 /a/private/f; settle
	fails "read root's 0600 file" as 2000 cat /b/rootdir/read
	as 2000 dd if=/etc/hostname of=/b/rootdir/write conv=notrunc,nocreat 2>/dev/null
	is "write root's 0644 file, opened without O_CREAT" "$(cat /a/rootdir/write)" r
	as 2000 sh -c 'echo w >/b/rootdir/creat' 2>/dev/null
	is "write it with O_CREAT, the name not looked up before" "$(cat /a/rootdir/creat)" r
	as 2000 sh -c 'echo w >>/b/rootdir/append' 2>/dev/null
	is "append to it" "$(cat /a/rootdir/append)" r
	stat /b/rootdir/trunc >/dev/null
	as 2000 sh -c 'echo w >/b/rootdir/trunc' 2>/dev/null
	is "write it with O_CREAT, the name known" "$(cat /a/rootdir/trunc)" r
	fails "truncate" as 2000 truncate -s 0 /b/rootdir/cut
	fails "chmod root's file" as 2000 chmod 777 /b/rootdir/chmod
	fails "chown root's file" as 2000 chown 2000 /b/rootdir/chown
	fails "chgrp root's file" as 2000 chgrp 2000 /b/rootdir/chgrp
	fails "touch root's file" as 2000 touch /b/rootdir/touch
	fails "create in root's 0755 folder" as 2000 sh -c 'echo x >/b/rootdir/new'
	fails "O_EXCL there" as 2000 sh -c 'set -C; echo x >/b/rootdir/new'
	fails "mkdir there" as 2000 mkdir /b/rootdir/newdir
	fails "symlink there" as 2000 ln -s x /b/rootdir/newlink
	fails "remove from it" as 2000 rm -f /b/rootdir/rm
	fails "rmdir in it" as 2000 rmdir /b/rootdir/sub
	fails "rename in it" as 2000 mv /b/rootdir/mv /b/rootdir/mv2
	fails "list a 0700 folder" as 2000 ls /b/private
	fails "read in a 0700 folder" as 2000 cat /b/private/f
	settle
	is "root's folder is as it was" "$(ls /a/rootdir | sort | xargs)" "append chgrp chmod chown creat cut mv read rm sub touch trunc write"
	is "and its files" "$(stat -c '%u %g %a %s' /a/rootdir/*[a-z] | sort -u | xargs)" "$(printf '0 0 600 2\n0 0 644 2\n0 0 755 0' | xargs)"
	is "and the time" "$(stat -c %Y /a/rootdir/touch)" 1000000000

	mkdir -m 1777 /a/tmp; settle
	as 1000 sh -c 'echo mine >/a/tmp/f; chmod 666 /a/tmp/f; mkdir -m 777 /a/tmp/open; echo x >/a/tmp/open/x'
	fails "remove another's from a sticky folder" as 2000 rm -f /b/tmp/f
	fails "rename another's in a sticky folder" as 2000 mv /b/tmp/f /b/tmp/g
	does "write another's 0666 file" as 2000 sh -c 'echo yours >>/b/tmp/f'
	is "and it is written" "$(cat /a/tmp/f | xargs)" "mine yours"
	does "remove another's from a 0777 folder" as 2000 rm -f /b/tmp/open/x

	# What must work still.
	does "a file made 0444 and written" as 1000 python3 -c '
import os
for d in "/a", "/b":
    f = os.open(d + "/tmp/ro" + d[1], os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o444)
    os.write(f, b"data"); os.fsync(f); os.write(f, b"more"); os.close(f)
    f = os.open(d + "/tmp/ro2" + d[1], os.O_CREAT | os.O_WRONLY, 0o444)
    os.write(f, b"data"); os.close(f)'
	is "with its mode" "$(stat -c '%u %a %s' /b/tmp/roa /a/tmp/rob /b/tmp/ro2a | sort -u | xargs)" "1000 444 4 1000 444 8"
	fails "and can't be opened to write again" as 1000 sh -c 'echo x >>/a/tmp/roa'
	does "written after a chmod 000, opened before" as 1000 python3 -c '
import os
f = os.open("/a/tmp/open0", os.O_CREAT | os.O_RDWR, 0o600)
os.write(f, b"one"); os.fchmod(f, 0); os.write(f, b"two"); os.fsync(f)
os.posix_fadvise(f, 0, 0, os.POSIX_FADV_DONTNEED)
assert os.pread(f, 9, 0) == b"onetwo"'
	mkdir /a/tmp/bin; cp /bin/busybox /a/tmp/bin/echo; chmod 711 /a/tmp/bin/echo; settle
	fails "a 0711 program can't be read" as 2000 cat /b/tmp/bin/echo
	is "but runs" "$(as 2000 /b/tmp/bin/echo runs)" runs
	does "chmod and touch of one's own" as 1000 sh -c 'chmod 640 /a/tmp/f && touch -d @5 /a/tmp/f && touch /a/tmp/f'
	does "chgrp to a group one is in" setpriv --reuid 1000 --regid 1000 --groups 1000,3000 chgrp 3000 /a/tmp/f
	fails "chgrp to another" setpriv --reuid 1000 --regid 1000 --groups 1000,3000 chgrp 4000 /a/tmp/f
	is "the group" "$(stat -c %g /a/tmp/f)" 3000
	[ $v != fuse ] || settle # the kernel goes by what it knows
	does "the group can read" setpriv --reuid 2000 --regid 2000 --groups 3000 cat /b/tmp/f
	fails "others can't" as 2000 cat /b/tmp/f
	as 1000 sh -c 'echo x >/a/tmp/suid; chmod 4777 /a/tmp/suid'; settle
	as 2000 sh -c 'echo y >>/b/tmp/suid'; settle
	is "setuid goes when another writes" "$(stat -c %a /a/tmp/suid)" 777
	mkdir /tmp/src; (cd /tmp/src && for d in $(seq 10); do mkdir $d; for f in $(seq 50); do echo "$d $f" >$d/$f; done; done
	chmod 444 1/*; chmod 500 2/*; chmod 4755 3/1; chmod 555 4; ln -s 1/1 link); chown -R 1000:1000 /tmp/src
	tar -C /tmp -cf /tmp/src.tar src
	as 1000 mkdir /a/tmp/home
	does "tar as an ordinary user" as 1000 tar -C /a/tmp/home -xpf /tmp/src.tar
	settle
	is "and all of it is there" "$(tar -C /b/tmp/home --sort=name -cf - src | md5sum)" "$(tar -C /tmp --sort=name -cf - src | md5sum)"
	does "git as an ordinary user" as 1000 sh -c 'export HOME=/a/tmp/home; cd /a/tmp/home/src && git init -q . && git -c user.email=a@b -c user.name=n add . && git -c user.email=a@b -c user.name=n commit -qm one && git fsck'
	does "rm -rf of one's own" as 1000 sh -c 'chmod 755 /a/tmp/home/src/4 && rm -rf /a/tmp/home'
}

basic() {
	m $v 20491 / /root1
	is "the root lists the buckets" "$(ls /root1 | xargs)" "files other"
	fails "making a bucket" mkdir /root1/new
	echo hello >/a/f
	is "close-to-open" "$(cat /b/f)" hello
	is "same inode number" "$(stat -c %i /a/f)" "$(stat -c %i /b/f)"
	echo more >>/b/f
	is "append on the other" "$(cat /a/f | xargs)" "hello more"
	mv /a/f /a/g; settle
	is "rename" "$(cat /b/g | xargs)" "hello more"
	fails "the old name is gone" cat /b/f
	head -c 5000000 /dev/urandom >/tmp/big
	cp /tmp/big /a/big
	head -c 100000 /dev/urandom >/tmp/mid
	for f in /tmp/big /b/big; do dd if=/tmp/mid of=$f bs=100000 seek=17 conv=notrunc status=none; done
	is "write in the middle" "$(md5sum </a/big)" "$(md5sum </tmp/big)"
	truncate -s 1234567 /tmp/big /a/big
	is "truncate" "$(md5sum </b/big)" "$(md5sum </tmp/big)"
	truncate -s 3000000 /tmp/big /b/big
	is "grown with zeros" "$(md5sum </a/big)" "$(md5sum </tmp/big)"
	chown 12:34 /a/big; chmod 4751 /a/big; touch -d @1000000000 /a/big; settle
	is "chown, chmod, utimes" "$(stat -c '%u %g %a %Y %s' /b/big)" "12 34 4751 1000000000 3000000"
	mkdir -m 1777 /a/tmp
	is "mkdir with a mode" "$(stat -c '%a %F' /b/tmp)" "1777 directory"
	setpriv --reuid 1000 --regid 1001 --clear-groups sh -c 'umask 027; echo x >/a/tmp/mine; mkdir /a/tmp/dir; ln -s t /a/tmp/link'
	is "a user's file" "$(stat -c '%u %g %a' /b/tmp/mine)" "1000 1001 640"
	is "a user's folder" "$(stat -c '%u %g %a' /b/tmp/dir)" "1000 1001 750"
	is "a user's link" "$(stat -c '%u %g' /b/tmp/link)" "1000 1001"
	fails "another can't read it" setpriv --reuid 2000 --regid 2000 --clear-groups cat /b/tmp/mine
	does "the group can" setpriv --reuid 2000 --regid 1001 --clear-groups cat /b/tmp/mine
	ln -s ../some/where /a/link
	is "symlink" "$(readlink /b/link)" ../some/where
	mkdir -p /a/d1/d2/d3; for i in 1 2 3; do echo $i >/a/d1/d2/d3/$i; done
	is "a folder moved from under its user" "$(cd /b/d1/d2 && mv /a/d1 /a/e1 && sleep 1.2 && cat d3/2)" 2
	is "mv of a folder" "$(cat /b/e1/d2/d3/* | xargs)" "1 2 3"
	is ".. after mv" "$(cd /b/e1/d2/d3 && cd ../.. && pwd -P)" /b/e1
	fails "rmdir of a full folder" rmdir /a/e1
	echo new >/a/n; echo old >/b/o; mv -f /a/n /a/o
	is "rename over a file" "$(cat /b/o)" new
	exec 5</b/o; rm /b/o
	is "removed while open" "$(cat <&5)" new
	exec 5<&-
	echo t >/root1/files/x; mv /root1/files/x /root1/other/x
	is "mv between buckets" "$(cat /root1/other/x)$(ls /a | grep -c '^x$')" t0
	python3 /t/locks.py excl /a /b && ok "O_EXCL from both" || bad "O_EXCL from both"
	mkdir /a/many; (cd /a/many && seq 1 5000 | xargs touch)
	is "a large folder" "$(ls /b/many | sort -n | md5sum)" "$(seq 1 5000 | md5sum)"
	rm -rf /b/many; is "rm -rf" "$(ls /a | grep -c many)" 0
	df /a | tail -1 | awk '{exit !($2 > 1000000)}' && ok df || bad df
}

bulk() {
	mkdir /tmp/src; (cd /tmp/src && for d in $(seq 30); do mkdir $d; for f in $(seq 100); do echo "$d $f $RANDOM" >$d/$f; done; done; chmod 600 3/*; ln -s 1/1 link)
	tar -C /tmp -cf /tmp/src.tar src
	t=$(date +%s); tar -C /a -xf /tmp/src.tar; echo "note v$v: 3000 small files unpacked in $(($(date +%s) - t)) s"
	is "tar of small files" "$(tar -C /b --sort=name -cf - src | md5sum)" "$(tar -C /tmp --sort=name -cf - src | md5sum)"
	cd /a/src && git init -q . && git config user.email a@b && git config user.name n && git add . && git commit -qm one
	is "git commit, seen by the other" "$(cd /b/src && git config --global --add safe.directory '*' && git status --porcelain | wc -l) $(cd /b/src && git log --oneline | wc -l)" "0 1"
	does "git fsck" git -C /b/src fsck
	cd /
	head -c 209715200 /dev/urandom >/tmp/200
	t=$(date +%s%N); cp /tmp/200 /a/200; t=$((($(date +%s%N) - t) / 1000000)); echo "note v$v: 200 MiB written in $t ms"
	want=$(md5sum </tmp/200)
	t=$(date +%s%N); got=$(md5sum </b/200); t=$((($(date +%s%N) - t) / 1000000)); echo "note v$v: and read by the other in $t ms"
	is "200 MiB" "$got" "$want"
	does "fio, verified" fio --name=v --directory=/a --size=48m --numjobs=3 --rw=randwrite --bsrange=1k-128k --verify=crc32c --do_verify=1 --end_fsync=1 --ioengine=psync --output=/tmp/fio.log
	does "fio, through the page cache of mmap" fio --name=m --directory=/b --size=16m --rw=randrw --bs=4k --verify=crc32c --ioengine=mmap --output=/tmp/fio2.log
}

case $suite in
basic*) basic ;;
users*) users ;;
bulk*) bulk ;;
drafts) python3 /t/drafts.py /a /b || fails=1 ;;
locks*) python3 /t/locks.py locks /a /b || fails=1 ;;
lost*) python3 /t/locks.py lost /a /b $server || fails=1 ;;
esac

cd /
for x in /root1 /a /b; do
	if mountpoint -q $x; then timeout 60 umount $x && ok "umount $x" || bad "umount $x"; fi
done
kill $server; wait $server || bad "the server"
grep -E 'panic|badly|error' /tmp/server.log && [ ${suite#lost} = "$suite" ] && bad "errors in the server's log"
tail -1 /tmp/server.log
[ $fails = 0 ] || { echo "$fails failed"; tail -40 /tmp/server.log; exit 1; }
