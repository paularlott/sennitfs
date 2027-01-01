FROM python:3.13-slim
# git only to fetch Ceph's tests, at a fixed version.
ARG S3TESTS=5b3987116eca0b4b8fa57d6b10f3db57bab196b6
RUN apt-get update -q && apt-get install -qy --no-install-recommends git ca-certificates && \
	git init -q /ceph && cd /ceph && git fetch -q --depth 1 https://github.com/ceph/s3-tests.git $S3TESTS && git checkout -q FETCH_HEAD && \
	pip install -q --no-cache-dir -r requirements.txt pytest-xdist pytest-timeout
