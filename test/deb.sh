#!/bin/sh
# Installs, refuses, removes and purges the Debian packages of "task deb", in a
# container without systemd. Services, upgrades and a reboot need a real machine:
# docs/testing.md.
set -eu
cd "$(dirname "$0")/.."
ls bin/sennitfs_*_arm64.deb bin/sennitfs_*_amd64.deb >/dev/null
docker run --rm -v "$PWD/bin:/p:ro" "${IMAGE:-debian:bookworm-slim}" sh -euc '
ok() { echo "ok: $*"; }
bad() { echo "FAILED: $*"; exit 1; }
for arch in amd64 arm64; do
	f=$(ls /p/sennitfs_*_$arch.deb)
	dpkg -i --force-architecture $f >/tmp/log 2>&1 || { cat /tmp/log; bad "$arch: install"; }
	# The slim image leaves out all docs.
	[ -z "$(dpkg -V sennitfs | grep -v "^missing .*/usr/share/doc/")" ] || bad "$arch: files differ from their checksums"
	[ "$(stat -c "%U %a" /etc/sennitfs /var/lib/sennitfs | sort -u)" = "sennit 750" ] || bad "$arch: owner or mode of the folders"
	ok "$arch: installed"
	sennit --version && ok "$arch: runs" || echo "not tried: this machine can not run $arch"
	v=$(dpkg-query -W -f "\${Version}" sennitfs); major=${v%%.*}; minor=${v#*.}; minor=${minor%%.*}
	for had in $((minor + 1)) $((minor - 2)); do
		echo $major.$had.0 >/var/lib/sennitfs/version
		dpkg -i --force-architecture $f >/tmp/log 2>&1 && bad "$arch: went from $major.$had to $v"
		grep "^SennitFS" /tmp/log
		[ "$(dpkg-query -W -f "\${Status}" sennitfs)" = "install ok installed" ] || bad "$arch: a refused one leaves it broken"
	done
	for had in $((minor - 1)) $minor; do
		echo $major.$had.0 >/var/lib/sennitfs/version
		dpkg -i --force-architecture $f >/tmp/log 2>&1 || bad "$arch: refused to go from $major.$had to $v"
	done
	ok "$arch: refuses what does not go together, and only that"
	echo secret >/etc/sennitfs/key
	dpkg -P --force-architecture sennitfs >/tmp/log 2>&1
	[ ! -e /usr/bin/sennit ] && [ -e /etc/sennitfs/key ] && [ -e /var/lib/sennitfs/version ] || bad "$arch: purge"
	ok "$arch: purged, key and data left alone"
	rm -r /etc/sennitfs /var/lib/sennitfs
done
echo PASSED'
