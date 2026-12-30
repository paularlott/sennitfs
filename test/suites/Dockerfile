# The test suites of test/posix.sh and test/nfs-suites.sh, each from a commit of
# its own, built once. The scripts make the image when there is none for this file.
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
	autoconf automake ca-certificates curl gcc git libc6-dev libtirpc-dev make pkg-config \
	groff-base time procps perl netbase nfs-common python3 python3-ply python3-gssapi python3-setuptools \
	&& rm -rf /var/lib/apt/lists/*

# A commit of a repository, without its history.
RUN printf '%s\n' '#!/bin/sh' 'set -e' 'git init -q $1' 'git -C $1 fetch -q --depth 1 $2 $3' 'git -C $1 checkout -q FETCH_HEAD' 'rm -rf $1/.git' >/usr/local/bin/at && chmod +x /usr/local/bin/at

RUN at /opt/pjdfstest https://github.com/pjd/pjdfstest 85a8aea9e685999ef0540392fd80535f873d7ff7 \
	&& cd /opt/pjdfstest && autoreconf -ifs && ./configure && make pjdfstest

RUN at /opt/cthon04 git://git.linux-nfs.org/projects/steved/cthon04.git 86a4501a6e1e415844dc632894a85a5253cc1505 \
	&& cd /opt/cthon04 && make all

RUN at /opt/pynfs git://git.linux-nfs.org/projects/cdmackay/pynfs.git cd4701827a8261fedbfb4c6e39029fb9671321a6 \
	&& cd /opt/pynfs && python3 setup.py build

# fsx as LTP 20180515 has it: one file that needs nothing else.
RUN mkdir /opt/fsx && cd /opt/fsx \
	&& curl -sfo fsx.c https://raw.githubusercontent.com/linux-test-project/ltp/20180515/testcases/kernel/fs/fsx-linux/fsx-linux.c \
	&& echo 'c9022567def37bf10f2a70e1e60523171b6f3c9ec21eee3e65de77c211d1f70d  fsx.c' | sha256sum -c \
	&& gcc -O2 -w -o fsx fsx.c
