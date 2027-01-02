# Notices

SennitFS
Copyright 2026 - 2027 Paul Arlott

Licensed under the Apache License, Version 2.0. The full text is in `LICENSE.txt`.

## From Knot Pro (copyright Paul Arlott)

The S3 server started from Knot Pro's `internal/filestore/s3`. It has been changed a lot, but these files are derived from it, as noted at the top of each:

- `internal/s3/server.go`, `list.go`, `multipart.go`, `sigv4.go`, `chunked.go`, `objects.go`

Knot Pro itself has a commercial licence. Its owner has decided to release the code in these files under the Apache License 2.0.

## From knot (Apache 2.0)

- `third_party/go-nfs`: knot's patched copy of [willscott/go-nfs](https://github.com/willscott/go-nfs) (Apache 2.0), with further changes. `README.knot.md` and `README.sennit.md` there list the changes. The licence is in `LICENSE`.

## In the web pages

- `internal/ui/assets/alpine.min.js`: [Alpine.js](https://github.com/alpinejs/alpine), CSP build 3.17.6, MIT. See `web/ALPINE-LICENSE`.
- `internal/ui/assets/apidocs/redoc.js.gz`: [Redoc](https://github.com/Redocly/redoc) 3.4.1, MIT, without the addresses that it would load images and icons from or send usage reports to. See `web/REDOC-LICENSE`.

## Go modules in the binary

| Licence | Modules |
| --- | --- |
| Apache 2.0 | cockroachdb (crlib, errors, logtags, redact, swiss, tokenbucket), go-git/go-billy, minio/minlz, prometheus (client_golang, client_model, common, procfs), RaduBerinde (axisds, btreemap) |
| MIT | beorn7/perks, BurntSushi/toml, cespare/xxhash, dustin/go-humanize, getsentry/sentry-go, klauspost/cpuid, kr/pretty, kr/text, pandatix/go-abnf, paularlott/cli, paularlott/gossip, paularlott/logger, shamaton/msgpack |
| BSD | **cockroachdb/pebble**, DataDog/zstd, fsnotify/fsnotify, gogo/protobuf, golang (snappy, x/crypto, x/exp, x/sys, x/text), google/uuid, **hanwen/go-fuse** (Linux only), klauspost/compress (parts Apache 2.0 and MIT), munnerz/goautoneg, pkg/errors, rogpeppe/go-internal, willscott/go-nfs-client, zeebo/xxh3, google.golang.org/protobuf |
| ISC | rasky/go-xdr |

Most of these come with Pebble, the store for metadata. `sentry-go` is one of them: Pebble's error package can use it to report crashes to a server. SennitFS never turns that on, so nothing is sent.

Anyone who distributes a binary must include the full licence texts. `task licenses` collects them, and they are included in the release zips and the container image.
