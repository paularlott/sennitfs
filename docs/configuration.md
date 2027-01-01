# Configuration

Each machine has one configuration with the roles it takes: a role runs when its section is there. `sennit run --help` lists all settings, with what they are if not set.

```toml
name = "node1"                       # different on each
cluster_key_file = "/etc/sennitfs/key" # with a master. Without: key_file = "/etc/sennitfs/node1.key"
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]  # those it begins with, the same on all
data = "/var/lib/sennitfs"
listen = "10.0.0.1:7700"             # TCP for SennitFS. UDP and TCP one port further for gossip, only with the cluster key

[master]                             # on those that are masters

# cache_mb = 1024                    # see "Memory" below
# session_time = "1m"                # when a mount is gone without a word, its locks are given to others after this

[chunks]
disks = ["/mnt/ssd1=30GB", "/mnt/ssd2=100GB"]  # how much to use of each, or without =: all but a little
# flush_every = "0s"                 # flush to disk before each answer, not once a second.
                                     # Also in [master]. See "Writing to disk" in design.md

[s3]
listen = "10.0.0.1:9000"

[nfs]
listen = "10.0.0.1:2049"
allow = ["10.0.0.0/24"]              # these are believed about who their users are
# root_squash = true
# v4_lease = "30s"                  # an NFSv4 client that is gone keeps its locks a third longer than this

[ui]
listen = "10.0.0.1:8080"
# user = "admin"                    # the first user, made when somebody signs in with this password
# password_file = "/etc/sennitfs/ui-password"   # while nobody may do everything yet: see web-ui.md

[alerts]                             # with a master, the same on all: tell people what is wrong
email_to = ["ops@example.com"]       # and more, or a webhook: see monitoring.md
email_from = "sennit@example.com"
smtp_server = "mail.example.com:587"

[metrics]                            # any process: for Prometheus, and health checks
listen = "127.0.0.1:7790"            # another address needs a token_file, or open = true
```

[Monitoring and alerts](monitoring.md) has the rest of the last two. They are no roles.

```bash
sennit run
```

**Where it is looked for**, by all commands:

1. what `--config` names, or else `SENNIT_CONFIG`
2. `sennit.toml` in the current folder
3. `/etc/sennitfs/sennit.toml`

The first that is there is used, alone. With `--masters` given the last two aren't looked at, and the key has to be given as well.

Make the cluster key once with `sennit key cluster` and put it on the machines with masters, readable only by the user SennitFS runs as. Other machines get a [key of their own](keys.md).

## Memory

Each part has settings of its own, also when several run in one process:

| Part | Setting | For what | If not set |
| --- | --- | --- | --- |
| Master, `[master]` | `cache_mb` | what is read of the metadata | 256 MB |
| Chunk server, `[chunks]`, **for each disk** | `cache_mb` | what is read of the list of chunks | 128 MB |
| | `sums_mb` | checksums, for reading parts of chunks | 64 MB at most |
| Mount, flags of `sennit mount` | `--content-cache-mb` | content of files | 128 MB, or 32 with a disk cache |
| | `--meta-cache-min-mb`, `--meta-cache-max-mb` | names and attributes of files | 256 and 512 MB |
| | `--disk-cache` | more content, on a disk | none |
| S3 and NFS, `[s3]` and `[nfs]` | `content_cache_mb`, `disk_cache` | content of files | as for a mount |
| NFS, `[nfs]` | `meta_cache_min_mb`, `meta_cache_max_mb` | names and attributes of files | 256 and 512 MB |

A process takes more than these add up to, as each part needs some for its work.

## Flags and environment

**Each setting can also be given by a flag or in the environment.** A flag goes before the environment, and that before the file:

| File | Environment | Flag |
| --- | --- | --- |
| `log_level = "debug"` | `SENNIT_LOG_LEVEL=debug` | `--log-level debug` |
| `flush_every = "3s"` in `[master]` | `SENNIT_MASTER_FLUSH_EVERY=3s` | `--master-flush-every 3s` |
| `flush_every = "3s"` in `[chunks]` | `SENNIT_CHUNKS_FLUSH_EVERY=3s` | `--chunks-flush-every 3s` |
| `disks = ["/a", "/b"]` in `[chunks]` | `SENNIT_CHUNKS_DISKS=/a,/b` | `--chunks-disks /a --chunks-disks /b` |

- **Which roles run is up to the file:** a role runs when its section is there. An environment variable for another role does nothing, and a flag for one is an error.
- **Keys and the UI's password** can only be given this way as files, `--key-file`, `--cluster-key-file` and `--ui-password-file`, as others on the machine can see a command line.
- **The secrets of `[alerts]` and `[metrics]`** can be given as files too, such as `--alerts-smtp-password-file`, or in the environment: `SENNIT_ALERTS_SMTP_PASSWORD`, `SENNIT_ALERTS_WEBHOOK_URL`, `SENNIT_ALERTS_WEBHOOK_SECRET` and `SENNIT_METRICS_TOKEN`. There is no flag that takes one itself.
- **The size after a disk's folder** (`30GB`, `1.5TB`) is the most SennitFS takes there, with all it needs besides content. New chunks go to the disks in proportion to what is left on each. With a smaller one than is in use, chunks move to other disks until it fits in with them; nothing moves if the others are no emptier. A change needs a restart of that chunk server.
- **Several chunk servers on one machine** need the same `machine` in `[chunks]`. Without it each counts as a machine of its own, and copies on them are lost together. `sennit status`, the web UI and the masters' log warn of different ones at one address. They can't tell when each has an address of its own.
- **Folders and files** in the configuration are relative to it, and otherwise to where SennitFS is started.
- Every command but `dev`, `key cluster` and `completion` takes `--masters`, `--key-file`, `--cluster-key-file` and `--log-level`, and with the masters and a key needs no file.
- **`--key-file` and `--cluster-key-file`** exclude each other: one that is given replaces the other in the file.
- `sennit dev` doesn't pass these variables on to its processes.

## A second network for copies

Optional. With this in `[chunks]`, chunk servers fetch chunks from each other over it, for the copies beyond the write copies and for repairs:

```toml
replication_listen = "10.1.0.1:7710"     # this machine's address on the second network, any free port
```

Clients and masters go on using `listen`. If the second network fails, or one of the two servers isn't on it, the first is used. `sennit status` lists who is on it.

## Compression

What is stored is compressed with S2 where that helps, by the mount or gateway that writes it. `compression = "off"` in `[s3]` or `[nfs]`, or `--compression off` for a mount, turns that off.
