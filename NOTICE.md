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
| Apache 2.0 | dgraph-io/badger, dgraph-io/ristretto, go-git/go-billy, go-logr/logr, go-logr/stdr, google/flatbuffers, opentelemetry (auto/sdk, otel, metric, trace) |
| MIT | BurntSushi/toml, cespare/xxhash, dustin/go-humanize, paularlott/gossip, paularlott/logger, shamaton/msgpack |
| BSD | google/uuid, klauspost/compress (parts Apache 2.0 and MIT), vmihailenco/msgpack, vmihailenco/tagparser, willscott/go-nfs-client, golang.org/x/sys, google.golang.org/protobuf |
| ISC | rasky/go-xdr |

Their full texts have to go with any binary that is given to others. That isn't done yet.
