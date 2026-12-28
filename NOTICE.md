# Notices

**Sennit itself has no licence yet.** That is for Paul Arlott to choose.

## From Knot Pro (commercial licence, copyright Paul Arlott)

The S3 server started from Knot Pro's `internal/filestore/s3`. It was changed a lot, but these files are derived from it and say so at the top:

- `internal/s3/server.go`, `list.go`, `multipart.go`, `sigv4.go`, `chunked.go`, `objects.go`

Before Sennit gets an open licence, Paul has to decide that this code may be under it.

## From knot (Apache 2.0)

- `third_party/go-nfs`: knot's patched copy of [willscott/go-nfs](https://github.com/willscott/go-nfs) (Apache 2.0), changed further. `README.knot.md` and `README.sennit.md` there list the changes. The licence is in `LICENSE`.

## In the web pages

- `internal/ui/assets/alpine.min.js`: [Alpine.js](https://github.com/alpinejs/alpine), CSP build 3.15.12, MIT. See `web/ALPINE-LICENSE`.
- `internal/ui/assets` styles: made with [Tailwind CSS](https://github.com/tailwindlabs/tailwindcss), MIT.

## Go modules in the binary

| Licence | Modules |
| --- | --- |
| Apache 2.0 | cockroachdb (crlib, errors, logtags, redact, swiss, tokenbucket), go-git/go-billy, matttproud/golang_protobuf_extensions, minio/minlz, prometheus (client_golang, client_model, common, procfs), RaduBerinde (axisds, btreemap) |
| MIT | beorn7/perks, BurntSushi/toml, cespare/xxhash, dustin/go-humanize, getsentry/sentry-go, kr/pretty, kr/text, paularlott/cli, paularlott/gossip, paularlott/logger, shamaton/msgpack |
| BSD | **cockroachdb/pebble**, fsnotify/fsnotify, gogo/protobuf, golang (protobuf, snappy, x/exp, x/sys, x/text), google/uuid, **hanwen/go-fuse** (Linux only), klauspost/compress (parts Apache 2.0 and MIT), pkg/errors, rogpeppe/go-internal, vmihailenco/msgpack, vmihailenco/tagparser, willscott/go-nfs-client, google.golang.org/protobuf |
| ISC | rasky/go-xdr |

Most of these come with Pebble, the store for metadata. `sentry-go` is one of them: Pebble's error package can use it to report crashes to a server. Sennit never sets that up, so it sends nothing.

Their full texts have to go with any binary that is given to others. That isn't done yet.
