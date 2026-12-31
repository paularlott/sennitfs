<img src="internal/ui/assets/logo.svg" alt="" width="96">

# SennitFS

**A distributed filesystem built for performance and resilience.**

LAN shared storage over **S3**, **NFS** and a **mount for Linux**, on several machines that each have a disk or more to spare. One Go binary, nothing else to run.

**The name:** *sennit* is a sailors' word for cord braided by hand from several strands. None of them is the rope, and it holds when one parts. Here the strands are your machines.

> **This is a proof of concept.** It is well tested for one (see [docs/testing.md](docs/testing.md)), but not on real servers, nor through a real power cut. Don't keep the only copy of anything on it.

- **Masters** (3 or 5) keep buckets, folders, files, S3 users and where chunks are. A write is acknowledged once a majority has it. If the active one goes, another takes over in about 5 seconds.
- **Chunk servers** store 1 MiB chunks on any number of disks. Equal chunks are stored once. Each is on as many machines as its bucket asks for, and that is kept up by itself.
- **S3 and NFS servers**, as many as you like, and **mounts** on Linux move data directly to and from the chunk servers. The same files are seen through all, with uid, gid and mode.

[docs/design.md](docs/design.md) says how it works, what can be lost, and whether CRDTs would do for the metadata.

## Try it

You need Go 1.27.5 or later, for its security fixes.

```bash
go build -o bin/sennit ./cmd/sennit
```

```bash
bin/sennit dev
```

This starts 3 masters, 4 chunk servers with 2 disks each, 2 S3 servers and 2 NFS servers, all on this machine and only reachable from it. It prints their addresses. Ctrl-C stops them. The data stays in `.dev`; delete that folder to start afresh.

`bin/sennit dev --single` starts one process that does all of it once, with its data in `.dev-single`. That is a cluster too: see [One machine](#one-machine).

**Web UI:** http://127.0.0.1:7780, user `admin`, password `sennit`. It shows the health of the cluster, throughput and requests over the last 15 minutes, hour or day, and what each server and disk does. Light, dark, or as the system is.

**Command line:**

```bash
SENNIT_CONFIG=.dev/admin.toml bin/sennit status
```

`bin/sennit --help` lists the commands, and `--help` after any of them what it takes. Long flags have two dashes. `source <(sennit completion zsh)` (or `bash`, `fish`, `powershell`) completes commands and flags, once `sennit` is in your `PATH`.

**S3**, here with rclone and the bucket `demo`:

```bash
. .dev/s3-user && rclone lsf ":s3,provider=Other,env_auth=true,endpoint='http://127.0.0.1:7790':demo"
```

**NFS**, on Linux, as root. `/demo` is a bucket and `/` has them all:

```bash
mount -t nfs -o vers=4.0,proto=tcp,port=7795 127.0.0.1:/demo /mnt
```

For NFSv3 use `vers=3,nolock,proto=tcp,mountproto=tcp,port=7795,mountport=7795`. **Don't mount it on a Mac yet:** files, links, locks and SQLite worked over 4.0 on macOS 27.2, but the Mac itself crashed in Apple's NFS driver while servers were being killed (see [docs/next.md](docs/next.md)).

**Mount**, on Linux, as root. About 6 to 7 times as fast as NFS for many small files:

```bash
bin/sennit mount --config .dev/mount.toml --path demo /mnt
```

Metadata of files and folders is kept in memory, some 600 bytes for each. Up to 256 MB stays (`--meta-cache-min-mb`), there is never more than 512 MB (`--meta-cache-max-mb`), and between the two, what wasn't used for 30 minutes is dropped (`--meta-cache-age`). With 900,000 files the whole process then took about 770 MB. It runs until it is stopped or `/mnt` is unmounted. The configuration only has to have the masters and a [key](#keys) for mounts. If the machine itself dies, new files closed in the last 10 ms or so may be missing; `--sync` prevents that, and is slower.

**Content in memory, or on a disk of this machine.** What was read or written last stays in memory, 128 MB of it (`--content-cache-mb`), besides what the kernel keeps. What wasn't used for 30 minutes is dropped (`--meta-cache-age`). For more, give it a folder on a local disk and a size:

```bash
bin/sennit mount --config .dev/m1.toml --disk-cache /var/cache/sennitfs=10GB /mnt
```

- **Several mounts and gateways can share the folder.** What one read or wrote, the others find there. For gateways it is `disk_cache` in `[s3]` and `[nfs]`.
- **It is never out of date**, as chunks never change: a changed file has others. It is still there after a restart.
- **It prunes itself.** What wasn't used for longest goes as it fills up. Its size is for all who share it, so give all the same.
- Writes go to the cluster first, as without it, and to the cache after. If that disk is slow, full or broken, only the cache suffers.
- Memory is then 32 MB unless you set it, which is for reading ahead.
- Content is on that disk as it is in the files, readable by root only.

**Copying a folder within the storage**, about 10 times as fast as rsync, as no content is read or sent:

```bash
sennit clone --chown 33:33 --exclude .git --exclude '*.log' /mnt/latest /mnt/3.26283.0
```

- It copies what is *in* the first folder into the second, as rsync does with a `/` at the end of the source.
- `--exclude` can be given several times and takes rsync's patterns: `.git` anywhere, `cache/` for folders only, `/tmp` for one directly in the source, `*`, `**`, `?` and `[a-z]`. `--exclude-from FILE` has one on each line. A comma separates patterns, so one with a comma in it has to be in a file. There is no `--include`.
- Files with the same size and time are left as they are, or copied as well with `--all`. `--delete` deletes what isn't in the source, but not what is excluded. `--dry-run` only shows what would be done.
- Owner and group are kept, unless `--chown` says otherwise (see below). Mode, times and symbolic links are kept as well. A file with several names becomes a file for each, as with `rsync -a`. Device nodes are only copied for root. Each file is there whole or not at all, but the copy as a whole isn't one moment of the source. If it is interrupted, run it again.
- **For root, into a new or empty folder in the same bucket and without `--exclude`, it takes well under a second** whatever the size, and the copy is one moment of the source. It can be used at once. The masters go on filling it for some seconds, which `sennit status` shows.

**Who may do it:**

| | What is needed | What it may do |
| --- | --- | --- |
| Both folders under one SennitFS mount, on Linux | Nothing: no configuration, no key | What this user could do with `cp` and `rm` |
| `demo:latest`, a bucket and path as in `knot file copy` (`demo::latest` is the same) | A [key](#keys) for `admin` or `mount`, or the cluster key | Everything, in the buckets the key is for |

- **An ordinary user** gets the files they may read, and the copies belong to them, without setuid. What they may not read, replace or delete is left and named, and the command then fails at the end. The group is kept if they are in it.
- **Root** keeps the uid and gid of every file and folder, and so does a key. `--chown USER:GROUP` forces all of the copy to others: `33:33`, `www-data:www-data`, or only one of the two with `33` or `:33`. In a container that is so for root with the capabilities for it (`CAP_CHOWN`, `CAP_DAC_OVERRIDE` and `CAP_FOWNER`), and not in a user namespace of its own.
- **If something else is mounted inside one of the folders**, such as a read-only `conf` in a container, it is refused, as the copy would get past that. Leave that folder out with `--exclude`, and it works.
- Anything without a bucket and a colon is a path on this machine.

To see a failover, find the active master with `status`, pause its process with `kill -STOP`, and go on using the files. (`dev` stops everything if one of its processes ends, so pause it rather than kill it.)

## Copies

Each bucket says on how many machines its chunks are kept, and how many of those copies a write waits for:

```bash
sennit bucket create --copies 3 --write-copies 2 media
```

```bash
sennit bucket copies media 3 --write-copies 3
```

- **The other copies are made right after,** by the chunk servers from each other. So whoever writes sends 2 copies rather than 3, and can go on writing with one of three machines down. That one gets its copies when it is back.
- **Until then there are only as many as the write waited for.** If all machines with those are lost for good before the others are made, the content is gone. `sennit status` shows how many chunks are waiting.
- **Without `--write-copies` it is 2,** or 1 with a single copy. 1 is allowed, but then one dead disk can take a file that was just saved. As many as `--copies` waits for all.
- Over S3, `CreateBucket` takes the headers `x-sennitfs-copies` and `x-sennitfs-write-copies`. The UI has both as well.
- **`--chunk-size`** sets what the files of a new bucket are cut in, from 4KiB to 4MiB, and can't be changed later (over S3 `x-sennitfs-chunk-size`, in bytes). The default, 1 MiB, is right for files. With 64KiB, reading here and there in large files is faster, as databases do, but there is 16 times as much metadata for them. Use it for databases that are larger than their own memory, and disks of virtual machines. It makes no difference to how fast they write, or how much goes to the disks. A database that is started on another machine, as the first one died, can open its files once `session_time` is over: MariaDB gives up after 30 seconds and has to be started again.
- `late_copies` in `[master]`, 32 by default, is how many are made at once.

### On which disks: tags

Give servers and disks tags. A tag is any word you like, SennitFS doesn't know what it means. Those of a server count for all its disks:

```bash
sennit server tag node1 dc=mel rack=1
sennit server tag node1 /mnt/ssd1 ssd     # only this disk
sennit server untag node1 rack=1
```

A bucket's copies can then ask for them:

| `--copies` | Means |
| --- | --- |
| `3` | 3 copies on any disks |
| `"3 ssd"` | on disks with the tag `ssd` |
| `"2 dc=mel+ssd"` | `+` is and: disks with both |
| `"3 dc=mel/dc=syd"` | `/` is or: in either place |
| `"2 dc=mel, 1 dc=syd"` | a comma begins another group: 2 here and 1 there |

```bash
sennit bucket create --copies "2 dc=mel, 1 dc=syd" media
sennit bucket copies media "3 ssd"        # what is there moves
```

- **Copies are always on different servers** if enough of them match. Only if fewer do than there are to be copies, others go on more disks of the same server. `status` counts those chunks as "on one server", and they part once another server matches. One that is only down is no reason to put copies together.
- **A rule never stops a write.** With no room where a copy belongs it goes to another server, `status` counts it as "at the wrong place", and it moves later.
- A tag that no disk has is refused in a rule, with a list of those there are.
- Tags are kept by the masters: no configuration to change and nothing to restart. The UI shows and sets them, and `sennit server list` shows them, with how full each disk is.

### Archiving: SSD to HDD

```bash
sennit bucket copies media "2 ssd" --archive-copies "3 hdd" --archive-after 7d
sennit promote media:2026/trip      # a file, or all in a folder, back to SSD
```

New files go to SSD. What wasn't written for 7 days moves to HDD. `--archive-copies none` ends it, and without a rule nothing is archived.

- **Only writing counts, not reading.** So a backup or a search changes nothing, and it can be told beforehand where a file will be. Renaming, `chmod`, `chown` and `sennit clone` don't count either: a clone is as old as what it was made from.
- **Two things bring content back:** writing it again, and `sennit promote`. Both start the time anew.
- **It goes by chunk, not by file.** Of a large file only the parts that are written come back.
- **Leave the rule off a bucket whose files are read a lot but seldom written**, such as the code of a website. Else they are read from HDD after that time.
- Files that share a chunk in one bucket share its time: the latest counts. **Buckets go by their own rule and time**, so a chunk used by two can be on SSD for one and on HDD for the other. Copies are on different machines, so with few of them each bucket gets a part of what it asks for.

## Disks and servers that come and go

Add a chunk server or a disk, or change a disk's limit, and chunks move by themselves until all disks are about equally full for their size. `sennit status` shows how much is left, and so does the web UI.

```bash
sennit server drain node2 /mnt/ssd1   # empty one disk, or leave out the folder for the whole server
sennit status                         # "nothing there is needed any more, can be taken away"
sennit server balance                 # even out now, --stop to stop it
```

By themselves chunks only move once a disk is 5 points from the average. `server balance` does it at once and more exactly, to within 0.2 points, also with `no_balance`. The web UI has a button for it.

`drain` asks first; `--yes` skips that, for scripts. In `[master]`: `balance_percent` (5) is how far from the average a disk may be before chunks move, `balance_mbps` (50) how fast they move, and `no_balance = true` switches it off.

## Run it on several machines

Each machine has one configuration with the roles it takes. Make the cluster key once with `sennit key` and put it on the machines with masters, readable only by the user SennitFS runs as. Other machines get a [key of their own](#keys) instead.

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
                                     # Also in [master]. See "Writing to disk" in docs/design.md

[s3]
listen = "10.0.0.1:9000"

[nfs]
listen = "10.0.0.1:2049"
allow = ["10.0.0.0/24"]              # these are believed about who their users are
# root_squash = true
# v4_lease = "30s"                  # an NFSv4 client that is gone keeps its locks a third longer than this

[ui]
listen = "10.0.0.1:8080"
# user = "admin"                    # who signs in with this password, and may do everything
password_file = "/etc/sennitfs/ui-password"
```

#### Memory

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

```bash
sennit run --config /etc/sennitfs/node1.toml
```

### Keys

The cluster key is the root of all others, and only masters need it. Give every other part a key of its own, so that a machine which is broken into can do no more than its part, and can be shut out:

```bash
export SENNIT_CONFIG=/etc/sennitfs/node1.toml       # one with the cluster key, for the first
sennit key create ops --role admin                # for the command line. Writes ops.key
sennit key create node4 --role chunks             # has to be named as the chunk server
sennit key create gate1 --role s3 --role nfs      # one process with two parts
sennit key create laptop --role mount --bucket photos --bucket music:ro
```

Copy the file to its machine, name it in the configuration with `key_file` in place of `cluster_key_file`, and delete it where it was made. This is all that a mount or the command line needs:

```toml
key_file = "/etc/sennitfs/laptop.key"
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
```

| Role | What it is for |
| --- | --- |
| `chunks` | A chunk server |
| `s3`, `nfs`, `mount` | Files. With `--bucket` only those buckets, and with `:ro` only for reading them |
| `ui` | The web UI: files, buckets, users and their tokens, draining |
| `admin` | The command line: all that `ui` may do, and also keys, masters and copies of the metadata |

- **`sennit key list`** shows the keys and their buckets, **`sennit key allow NAME --bucket ...`** changes the buckets at once, without a new file, and **`sennit key revoke NAME`** makes a key useless: at once with the masters, and within seconds with chunk servers. A chunk server that can't reach a master goes on with the last list it had.
- **An S3 server held to some buckets** serves only those S3 users who can do no more than it can: no admins, and nobody with access to another bucket. It makes and deletes no buckets.
- **For reading only** means no locks either, and no change of times.
- **A process with a master** needs the cluster key alone, for all its roles.
- **Moving a cluster that has the cluster key everywhere:** nothing has to be done at once, as that key goes on working for any part. Make a key for a part, change its configuration, restart it, delete the cluster key there, and go on with the next. A machine that had the cluster key could have kept it: only a new cluster has a new one.

### Users

A user is one person or program, with all that they may do in one place:

```bash
sennit user create anna --write photos --read music --uid 1000 --gid 1000 --ui read
sennit user token anna                       # writes ACCESSKEY.token
sennit user access anna --write photos       # from now on this and nothing else
```

| What | How it is set | What it does |
| --- | --- | --- |
| Buckets | `--read`, `--write`, `--admin` | Which ones the user can read, or read and write, over S3 and with the token. None unless given. `--admin` is all, and making and deleting them over S3 |
| uid and gid | `--uid`, `--gid` | Own the files that the user makes over S3. A mount and NFS give each file the uid of who makes it on that machine |
| Web UI | `--ui read` or `--ui write` | `read` sees the state of the cluster and all buckets, and opens files only in the user's own. It changes nothing. `write` may do everything there, also give rights. None unless given |
| Token | `sennit user token` | A `key_file` for `sennit mount` and NFS servers, for the user's buckets |
| Control | `--control` with `token` | The token may also look after the cluster on the command line. **That includes making users and keys, so in effect it is everything** |

- **All of it is in the web UI too**, under Users.
- **Rights change at once** for tokens, within 2 seconds in the web UI and within 30 over S3, without a new token or signing in again. Deleting a user ends the token as well.
- **Secret key, made up password and token are shown once.** A user has one token: a new one ends the one before. For machines that should be shut out one by one, make a user for each, or [keys](#keys).
- **The account in `[ui]`** is separate from these, and works also while no master is active. Leave out its password to have only users. There is no password unless one is set.

```bash
sennit mount --key-file anna.token --masters node1=10.0.0.1:7700 --masters node2=10.0.0.2:7700 --masters node3=10.0.0.3:7700 /mnt
```

NFS itself knows no tokens: the token says what the NFS server may do, and everybody the server lets in can do that.

**A second network for copies** is optional. With this in `[chunks]`, chunk servers fetch chunks from each other over it, for the copies beyond the write copies and for repairs:

```toml
replication_listen = "10.1.0.1:7710"     # this machine's address on the second network, any free port
```

Clients and masters go on using `listen`. If the second network fails, or one of the two servers isn't on it, the first is used. `sennit status` lists who is on it.

**What is stored is compressed** with S2 where that helps, by the mount or gateway that writes it. `compression = "off"` in `[s3]` or `[nfs]`, or `--compression off` for a mount, turns that off.

Leave out the sections a machine shouldn't do. `sennit run --help` lists all settings.

**Each setting can also be given by a flag or in the environment.** A flag goes before the environment, and that before the file:

| File | Environment | Flag |
| --- | --- | --- |
| `log_level = "debug"` | `SENNIT_LOG_LEVEL=debug` | `--log-level debug` |
| `flush_every = "3s"` in `[master]` | `SENNIT_MASTER_FLUSH_EVERY=3s` | `--master-flush-every 3s` |
| `flush_every = "3s"` in `[chunks]` | `SENNIT_CHUNKS_FLUSH_EVERY=3s` | `--chunks-flush-every 3s` |
| `disks = ["/a", "/b"]` in `[chunks]` | `SENNIT_CHUNKS_DISKS=/a,/b` | `--chunks-disks /a --chunks-disks /b` |

- **Which roles run is up to the file:** a role runs when its section is there. An environment variable for another role does nothing, and a flag for one is an error.
- **Keys and the UI's password** can only be given this way as files, `--key-file`, `--cluster-key-file` and `--ui-password-file`, as others on the machine can see a command line.
- **The size after a disk's folder** (`30GB`, `1.5TB`) is the most SennitFS takes there, with all it needs besides content. New chunks go to the disks in proportion to what is left on each. With a smaller one than is in use, chunks move to other disks until it fits in with them; nothing moves if the others are no emptier. A change needs a restart of that chunk server.
- **Folders and files** in the configuration are relative to it, and otherwise to where SennitFS is started.
- `status`, `bucket`, `user`, `key`, `server`, `master` and `mount` take `--masters`, `--key-file`, `--cluster-key-file` and `--log-level`, and with the masters and a key need no file.
- **`--key-file` and `--cluster-key-file`** exclude each other: one that is given replaces the other in the file.
- `sennit dev` doesn't pass these variables on to its processes.

- **A master restored from a backup:** start it once with `--recover-master`.
- **All masters lost for good:** see below.
- **All machines lost power:** the cluster starts by itself once every master is back. If one never will be, start the others once with `--trust-master-data`.
- **A new version:** those with the same first two numbers (0.1.0 and 0.1.5) work together, so machines can be updated one after another. Others refuse each other: unmount, stop all, and start all with the new one. There is no way back to an older one, as it can't read what the new one stored. `sennit --version` says which it is.
- **A disk that was replaced:** start its chunk server once with `--accept-new-disks`.
- **A new bucket's top folder** belongs to root with mode 0755 unless you say otherwise, so ordinary NFS users can't write there until you `chown` it.

### One machine

A cluster can begin with one machine and grow while it is used. This is all it takes:

```toml
name = "node1"
cluster_key_file = "/etc/sennitfs/key"
masters = ["node1=10.0.0.1:7700"]
data = "/var/lib/sennitfs"
listen = "10.0.0.1:7700"

[master]
[chunks]
disks = ["/mnt/ssd1"]
[s3]                       # and [nfs], [ui], as you need them
listen = "10.0.0.1:9000"
```

Nothing is there twice, and `sennit status` and the web UI say so: **if that machine's disks are lost, all is lost**. New buckets get one copy while all chunk servers are on one machine, and two after that. Use an address that other machines can reach from the start.

To grow, start more machines with chunk servers, then more masters as below, and raise the copies: `sennit bucket copies NAME 2`. The missing ones are made at once.

### Adding, replacing and removing masters

```bash
sennit master list
sennit master add node4=10.0.0.4:7700
sennit master remove node1             # asks first. Also for one that is gone for good
```

1. **Start the new one first**, with a `[master]` section, a name of its own, `advertise` if `listen` isn't what the others can reach, and in `masters` those there are. It then waits to be added.
2. **Add it.** It copies the metadata first, and the command says how far it is.
3. **One at a time.** To replace a dead master, remove that first and then add the new one.

- **Have 1, 3 or 5.** Three go on when one is down, five when two are. Two are worse than one: nothing can be written when either is down, and then the dead one can't be removed either. So go on from two to three right away.
- **`masters` in the configuration is whom to ask.** The masters themselves keep who they are, and all others ask them, so nothing has to be edited or restarted after a change, as long as one address in a process's list, or one it learned since, still answers. Put the new list in the files when it suits you: a process without a data folder, such as a mount, knows only that after a restart.
- **A new cluster begins with that list**, and only then it has to be the same on each of them.
- **A master at another address:** start it there, and say so with `sennit master add NAME=NEW`.
- **A removed master** can be stopped. Added again it copies all anew, under its old name.

### A copy of the metadata, for when all masters are lost

Content is on the chunk servers, but which files it belongs to is only on the masters. If the disks of all of them are gone, a copy of their metadata is what brings the files back. Make one from cron, once a day for instance:

```bash
sennit master backup /backup/sennit.copy --keep 7 --config /etc/sennitfs/node1.toml
sennit master backup --chunk-servers --config /etc/sennitfs/node1.toml     # or on up to 3 chunk servers' disks, the last 3 kept
```

Both can be given at once. The file has names, owners, S3 users and where chunks are, and no content. It is there whole or not at all, and the exit code says if it failed. It isn't encrypted (S3 secrets are), so keep it where only root can read. The cluster key isn't in it, and without that key it can't be used: **keep a copy of the key elsewhere too**.

**Set `unused_time` in `[master]` to more than the time between copies**, such as `"26h"` for a daily one. Content that no file uses any more is deleted after `unused_time`, 10 minutes by default, and some 10 minutes more. With the default, files changed or deleted after the copy come back without their content. What it costs is disk space: all that is overwritten or deleted in 26 hours stays that long, with all its copies. The command warns when the copy before is older than `unused_time`.

To start again from a copy:

1. Stop what is left of the masters. If one still has its data, use that instead: the command says how.
2. On one machine that is to be a master: `sennit master rescue /backup/sennit.copy --config ...`, or `--chunk-servers 10.0.0.1:7700,10.0.0.2:7700` for the newest one there. It shows how old the copy is and asks.
3. Start that master. It is the only one, and the cluster works again. Until there are others its disk has the only copy of the metadata, so start two more with no data and add each: `sennit master add NAME=HOST:PORT`.
4. Restart S3 and NFS servers that went on running, and remount. They can go on showing changes from after the copy.
5. `sennit master damaged` lists the files that can't be read, once all chunk servers are back.

Everything done after the copy is lost. So are keys: one made after it isn't known, and has to be made again. **One revoked after it is good again**: look at `sennit key list`. An old master that turns up later is refused. Chunks stored after the copy are in no file now; they are kept for 30 days (`rescue_wait` in `[master]`) and counted by `sennit master damaged`, but nothing puts them back into files.

## Tests

All but the first four need Docker. They use containers of their own and remove them.

| Command | What it does |
| --- | --- |
| `go test -race ./...` | Unit tests, a simulation of the masters' log, S3 with rclone if it is installed |
| `test/cli.sh` | Every command but `mount`, on a small cluster of its own |
| `test/keys.sh` | A key for each part: what mounts and S3 servers held to some buckets can't do, also with requests made by hand, and what is left of a revoked key |
| `test/mutate-mlog.sh` | Breaks each safety rule of the log in turn, to see that a test notices |
| `test/journal.sh` | Kills the mount that SQLite and MariaDB write on, alone and with a chunk server or master, and has them checked on another |
| `test/mutate-journal.sh` | Breaks each rule of files' journals, to see that the tests notice |
| `test/mutate-ahead.sh` | The same for working on changes ahead, and for the records that masters keep in memory |
| `test/mutate-holds.sh` | The same for the rules by which a mount makes files in its own memory |
| `test/mutate-sync.sh` | The same for the locks that a mount gives out by itself |
| `test/fault/run.sh 8 4 -chunks 4` | **The failure test:** 8 runs, 4 at once. Real processes are killed, paused, cut off and brought back with old data during writes |
| `test/locks.sh` | Locks between two mounts, while the active master is killed, and after a mount that has one is |
| `test/network.sh` | Three machines on two networks: what goes over which, with the second one down, and after a lost disk |
| `test/balance.sh` | Chunks moving: a server and a disk added, a limit shrunk, a disk drained, with the active master and a chunk server killed meanwhile |
| `test/place.sh` | Copies by tags: rules change, old chunks are archived and come back, copies share a server and part, with the active master and a chunk server killed meanwhile |
| `test/cache.sh` | A disk cache that two mounts share: read with all chunk servers stopped, pruned, damaged, and its disk full |
| `test/db.sh` | How fast MariaDB, SQLite and small synced writes are on a mount, and that nothing is lost when they are killed |
| `test/read.sh` | How fast small reads here and there, a large file and many small files are with nothing cached, over a network with a delay |
| `test/sync.sh` | Small synced writes and databases with a delay on the network, and how long each kind of request took |
| `test/db-one.sh` | The same in one folder, also on the mount of a real cluster |
| `test/copies.sh` | Copies made after the write, with a chunk server down and the active master killed |
| `test/masters.sh` | A cluster that begins as one process, grows to three machines, loses the first for good, and shrinks again, with files written all along |
| `test/rescue.sh` | All masters lost for good, and the cluster started again from a copy of the metadata |
| `test/mutate-rescue.sh` | Breaks each rule of that in turn, to see that a test notices |
| `test/clone.sh` | Who may do what with `sennit clone` |
| `test/whole.sh` | How long `sennit clone` of a whole folder takes, and using the copy at once |
| `test/mutate-clone.sh` | Breaks each rule of that in turn, to see that a test notices |
| `test/posix.sh` | pjdfstest and fsx with mmap on a mount. What is expected to fail is listed in `test/suites/` |
| `test/nfs-suites.sh 4` | The Connectathon tests, pjdfstest and pynfs on the NFS server, over NFSv4.0 (or `3`, without pynfs) |
| `test/nfs.sh 4` | A whole cluster in a container, mounted over NFSv4.0 (or `3`) and used over S3 as well, also during a failover |
| `internal/nfs/linuxtest/run.sh` | The NFS server and the mount in detail, with Linux's kernel |
| `test/mount.sh` | Two mounts of a whole cluster: one killed, one stopped in use, and a failover |
| `test/tree.sh FOLDER fuse` | Times copying a folder in, and rsync from there to another |

## Licence

None yet: that is for Paul to choose. Some of the S3 code comes from Knot Pro, whose licence is commercial. See [NOTICE.md](NOTICE.md).
