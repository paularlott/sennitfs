# Configuration

Each machine has one configuration file with the roles it runs: a role runs when its section is in the file. `sennit run --help` lists all settings with their defaults.

```toml
name = "node1"                       # different on each machine
cluster_key_file = "/etc/sennitfs/key" # for a machine with a master. Without one: key_file = "/etc/sennitfs/node1.key"
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]  # the first masters of the cluster, the same on all machines
data = "/var/lib/sennitfs"
listen = "10.0.0.1:7700"             # TCP for SennitFS. Gossip uses UDP and TCP one port after it, only with the cluster key

[master]                             # on the machines that are masters

# cache_mb = 1024                    # see "Memory" below
# session_time = "1m"                # release the locks of a mount after this long without contact

[chunks]
disks = ["/mnt/ssd1=30GB", "/mnt/ssd2=100GB"]  # how much to use of each disk. Without a size: nearly all of it
# flush_every = "0s"                 # flush to disk before every reply, not once a second.
                                     # Also in [master]. See "Writing to disk" in design.md

[s3]
listen = "10.0.0.1:9000"

[nfs]
listen = "10.0.0.1:2049"
allow = ["10.0.0.0/24"]              # the server trusts what these clients say about who their users are
# root_squash = true
# v4_lease = "30s"                  # if an NFSv4 client takes a third longer than this to renew its lease, its locks are released

[ui]
listen = "10.0.0.1:8080"           # with HTTPS
# tls = false                       # plain HTTP
# user = "admin"                    # the first user, created when somebody signs in with this password
# password_file = "/etc/sennitfs/ui-password"   # and no user has full access yet: see web-ui.md

[alerts]                             # on machines with a master, the same on all: tells people about problems
email_to = ["ops@example.com"]       # there are more settings, and a webhook: see monitoring.md
email_from = "sennit@example.com"
smtp_server = "mail.example.com:587"

[metrics]                            # in any process: for Prometheus, and health checks
listen = "127.0.0.1:7790"            # any other address needs a token_file, or open = true
```

The last two sections, `[alerts]` and `[metrics]`, aren't roles. [Monitoring and alerts](monitoring.md) describes the rest of their settings.

```bash
sennit run
```

**Where the configuration is found.** All commands look in these places, in this order:

1. the file given with `--config`, or else with `SENNIT_CONFIG`
2. `sennit.toml` in the current folder
3. `/etc/sennitfs/sennit.toml`

Only the first file found is used. If you give `--masters`, the last two places are skipped, and you must give the key as well.

Create the cluster key once with `sennit key cluster` and copy it to the machines with masters. Only the user that SennitFS runs as should be able to read it. Other machines get a [key of their own](keys.md).

## Memory

Each part has its own memory settings, even when several parts run in one process:

| Part | Setting | What it caches | Default |
| --- | --- | --- | --- |
| Master, `[master]` | `cache_mb` | metadata that was read | 256 MB |
| Chunk server, `[chunks]`, **for each disk** | `cache_mb` | the list of chunks | 128 MB |
| | `sums_mb` | checksums, for reading parts of chunks | 64 MB at most |
| Mount, flags of `sennit mount` | `--content-cache-mb` | content of files | 128 MB, or 32 with a disk cache |
| | `--meta-cache-min-mb`, `--meta-cache-max-mb` | names and attributes of files | 256 and 512 MB |
| | `--disk-cache` | more content, on a disk | none |
| S3 and NFS, `[s3]` and `[nfs]` | `content_cache_mb`, `disk_cache` | content of files | as for a mount |
| NFS, `[nfs]` | `meta_cache_min_mb`, `meta_cache_max_mb` | names and attributes of files | 256 and 512 MB |

A process uses more memory than the sum of these, as each part also needs some for its work.

## Flags and environment

**You can also give each setting as a flag or an environment variable.** A flag overrides the environment variable, which overrides the file:

| File | Environment | Flag |
| --- | --- | --- |
| `log_level = "debug"` | `SENNIT_LOG_LEVEL=debug` | `--log-level debug` |
| `flush_every = "3s"` in `[master]` | `SENNIT_MASTER_FLUSH_EVERY=3s` | `--master-flush-every 3s` |
| `flush_every = "3s"` in `[chunks]` | `SENNIT_CHUNKS_FLUSH_EVERY=3s` | `--chunks-flush-every 3s` |
| `disks = ["/a", "/b"]` in `[chunks]` | `SENNIT_CHUNKS_DISKS=/a,/b` | `--chunks-disks /a --chunks-disks /b` |

- **The file decides which roles run:** each role that has a section is started. An environment variable for another role is ignored, and a flag for one is an error.
- **Keys and the web UI's password** can only be given this way as files, with `--key-file`, `--cluster-key-file` and `--ui-password-file`, because other users of the machine can see a command line.
- **The secrets of `[alerts]` and `[metrics]`** can also be given as files, such as `--alerts-smtp-password-file`, or in the environment: `SENNIT_ALERTS_SMTP_PASSWORD`, `SENNIT_ALERTS_WEBHOOK_URL`, `SENNIT_ALERTS_WEBHOOK_SECRET` and `SENNIT_METRICS_TOKEN`. No flag takes the secret itself.
- **The size after a disk's folder** (`30GB`, `1.5TB`) is the most that SennitFS uses on that disk, including everything it stores besides content. New chunks are spread over the disks in proportion to the space left on each. If you set a limit below what is already in use, chunks move to other disks until this disk is as full for its size as the others. Nothing moves if the others are no emptier. Restart the chunk server after changing a limit.
- **Several chunk servers on one machine** need the same `machine` in `[chunks]`. Without it each one counts as a separate machine, and copies on them are lost together. `sennit status`, the web UI and the masters' log warn when chunk servers at one address have a different `machine`. They can't detect this when each chunk server has its own address.
- **Relative paths** in the configuration are relative to the configuration file. Anywhere else they are relative to the folder SennitFS is started in.
- **Every command except `dev`, `key cluster` and `completion`** takes `--masters`, `--key-file`, `--cluster-key-file` and `--log-level`. With the masters and a key, a command needs no configuration file.
- **`--key-file` and `--cluster-key-file`** can't be combined: giving either one replaces the other in the file.
- **`sennit dev`** doesn't pass these environment variables on to its processes.

## A separate storage network

By default, everything uses `listen`. If your servers have a second network between them, give every machine with a master or chunk server an address on it as well, with `storage_listen`. In this example, `10.0.0.x` is the public network and `10.1.0.x` is the storage network.

**A server with a master and a chunk server.** `node2` and `node3` are the same, with their own names and addresses:

```toml
name = "node1"
cluster_key_file = "/etc/sennitfs/key"
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]   # public addresses
data = "/var/lib/sennitfs"
listen = "10.0.0.1:7700"             # public: mounts and gateways connect here
storage_listen = "10.1.0.1:7700"     # storage: the other masters and chunk servers connect here

[master]

[chunks]
disks = ["/mnt/ssd1"]
```

**A server with only a chunk server.** It is on both networks too, because gateways read and write chunks directly on it:

```toml
name = "node4"
key_file = "/etc/sennitfs/node4.key"  # from: sennit key create node4 --role chunks
masters = ["node1=10.1.0.1:7700", "node2=10.1.0.2:7700", "node3=10.1.0.3:7700"]   # storage addresses
data = "/var/lib/sennitfs"
listen = "10.0.0.4:7700"             # public: mounts and gateways read and write chunks here
storage_listen = "10.1.0.4:7700"     # storage: for copies to and from other chunk servers, and for the masters

[chunks]
disks = ["/mnt/ssd1"]
```

**An NFS gateway.** It is only on the public network and has no `storage_listen`. It connects to `listen` of the masters and of all chunk servers, `node4` too. Only the masters are in its configuration, and they tell it where the chunk servers are:

```toml
name = "nfs1"
key_file = "/etc/sennitfs/nfs1.key"  # from: sennit key create nfs1 --role nfs
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]   # public addresses
data = "/var/lib/sennitfs"
listen = "127.0.0.1:7700"            # nobody needs to connect to this

[nfs]
listen = "10.0.0.50:2049"            # NFS clients connect here
allow = ["10.0.0.0/24"]
```

When an NFS client saves a large file in a bucket with 3 copies and 2 write copies:

1. The client sends the data to `nfs1` over the public network.
2. `nfs1` gets the addresses of chunk servers from the active master, and sends each chunk to one of them, for example `node4`. Both go over the public network.
3. While `node4` stores the chunk, it passes it on to a second chunk server over the storage network. `nfs1` only hears that the chunk is stored when both have it. This is as safe as sending it to both, but uses the public network only once.
4. `nfs1` tells the active master about the file over the public network. The masters copy that change to each other over the storage network.
5. A third chunk server fetches its copy over the storage network.

Chunks of up to 64 KB are different in step 2: `nfs1` sends them to both chunk servers itself, over the public network.

This is what uses which network:

| From | To | Network |
| --- | --- | --- |
| Mounts, S3, NFS and web UI servers, the `sennit` command | Masters and chunk servers | public |
| Chunk servers | Chunk servers: copies, repairs, rebalancing | storage |
| Chunk servers | Masters, and the other way round | storage |
| Masters | Masters: copying the metadata log | storage |
| Masters, and other machines with the cluster key | Each other: gossip | public |

- **Clients only need the public network.** So an NFS server on a laptop works without any access to the storage network: see [Mac](nfs.md#mac). Clients send data directly to the chunk servers, so the public network needs to be fast too.
- **This is also true for mounts and gateways on the servers themselves:** they use the public addresses.
- **`masters` is only for the first contact.** After that, masters and chunk servers tell each other their storage addresses, and use those. So on a server with only a chunk server, the public addresses work there too. On a server with a master, `masters` must have the public addresses, as they are what the masters are known by in the whole cluster. `sennit status` shows who is on the storage network.
- **If the storage network fails,** this traffic uses the public network until it works again. Programs that save files at that moment can wait up to about 10 s. The log says so. The same happens for a machine without `storage_listen`, and for one that starts before it has its storage address: it begins to use the address as soon as it is there.
- **Anyone who can reach `listen` still needs a key.** All connections are encrypted, and each side proves who it is.
- **Firewall:** on the storage network only the TCP port of `storage_listen` is used. Clients need the TCP port of `listen` on all masters and chunk servers. Between the masters, and any other machine with the cluster key, the next port is also needed, for gossip (TCP and UDP).
- **If the others must use another address** than the one in `storage_listen`, set `storage_advertise`.

**If your cluster only listens on the storage network now,** you can move it while it runs. Do this on one machine after another, and wait until `sennit status` shows that all is well before the next:

1. Move the address in `listen` to `storage_listen`, with the same port, and set `listen` to the machine's public address. Change `masters` to the public addresses. Others still reach the machine at its old address, as it is now the storage address.
2. Restart SennitFS. Restart mounts on that machine too, as they read the same file.

Start with the masters. Until the first of them has restarted, no master answers at its new address. So `sennit status` fails on a machine whose file is changed already: run it on another one. That is no problem for the cluster, which goes on with the old addresses.

When all machines are done, tell the cluster the new address of each master:

```bash
sennit master add node1=10.0.0.1:7700
sennit master add node2=10.0.0.2:7700
sennit master add node3=10.0.0.3:7700
```

Then restart SennitFS on the servers once more, again one after another. Until then, gossip still tries the old addresses too, which does no harm.

## Compression

The mount or gateway that writes data compresses it with S2 where that saves space. To turn this off, set `compression = "off"` in `[s3]` or `[nfs]`, or use `--compression off` for a mount.
