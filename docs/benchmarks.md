# Benchmarks

How SennitFS compares with four other filesystems on the same small servers, followed by what it writes to disk and how much space and memory it needs. Older figures are in the history of this file.

## Compared with MooseFS, CephFS, CubeFS and SeaweedFS

- **Servers:** four, each with 30 to 61 GB of memory and one consumer SATA SSD, connected by a storage network of 2.5 Gbit/s. The SSDs were empty at the start of each system's tests. The servers also run other things, so this is not a clean laboratory. Each system could use at most 8 GB of memory on each server.
- **Client:** a mount on one of the four servers, which also stores chunks. Some reads therefore need no network. This is the same for all systems.
- **Copies:** two copies of the content. The metadata is on three servers, except for MooseFS, whose free edition has one master.
- **Versions:** SennitFS 0.9.0, MooseFS Community Edition 4.59.3, CephFS 20.2.0 with the kernel's client, CubeFS 3.6.0, SeaweedFS 4.60. None was tuned beyond what is described here.
- **SennitFS** was measured with both settings of `flush_every`. With `"1s"`, the default, synced data is on two machines when the sync is answered, and on their disks within a second. With `"0s"` it is on their disks before the sync is answered, so nothing synced is lost even if all machines lose power at the same moment. CephFS does that too.
- **Files:** a PHP project of 123,407 files in 19,428 folders, 1.98 GB.

Each result is the middle of three runs, with the lowest and highest in brackets, or both results where there were two runs. **Bold marks the best result, and any result within 3% of it.**

| Test | Unit | Better | SennitFS, `"1s"` | SennitFS, `"0s"` | MooseFS | CephFS | CubeFS | SeaweedFS |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| **The PHP project** | | | | | | | | |
| Copied from a local SSD into the storage, `rsync` | seconds | lower | **96.7, 96.9** | **95.9, 97.2** | 748 | 277, 284 | 1,687 | stopped after 2,700, with a third done |
| Copied from one folder to another | seconds | lower | **106, 112** | **107, 114** | 756 | 340, 345 | 1,659 | stopped after 2,700 |
| `rsync` with nothing to copy, just mounted, so nothing is cached | seconds | lower | **35.8, 36.2** | **35.8, 36.6** | 48.9 | 62.2, 62.4 | 108 | – |
| `rsync` with nothing to copy, repeated right after, names and attributes are cached | seconds | lower | 2.87, 2.99 | 2.80, 2.95 | 47.6 | **1.73, 1.74** | 74.0 | – |
| Clone of the folder | seconds | lower | 0.10 (0.03 to 0.22) | **0.09 (0.04 to 0.11)** | 0.18 (0.17 to 0.22) | not tested | not available | not available |
| `rm -rf` of a copy | seconds | lower | **29.9** | 57.2 | 49.0 | 367 | 252 | – |
| **One file of 4 GB** | | | | | | | | |
| Written | seconds | lower | 19.0 (18.4 to 19.2) | 18.5 (18.4 to 18.7) | 18.4 (17.0 to 18.4) | 19.5 (19.2 to 19.6) | **17.6 (17.5 to 17.8)** | 19.3 (18.4 to 19.8) |
| Read, nothing cached | seconds | lower | 11.9 (11.8 to 12.6) | **11.2 (11.1 to 12.0)** | 13.7 (13.1 to 14.6) | 13.9 (13.6 to 15.7) | 18.7 (18.6 to 19.1) | 16.0 (14.3 to 16.8) |
| **20,000 files of 0.3 to 16 KB, 1 process** | | | | | | | | |
| Created, until all are stored | seconds | lower | **7.8 (7.5 to 8.0)** | 9.6 (9.4 to 9.9) | 57.5 (54.8 to 61.7) | 15.3 (15.1 to 18.2) | 93.0 (92.9 to 95.2) | 217 (216 to 218) |
| Read, nothing cached | seconds | lower | **20.7 (19.9 to 22.7)** | **21.2 (20.5 to 21.6)** | 29.3 (28.6 to 32.0) | 40.1 (38.6 to 41.0) | 33.6 (33.2 to 34.1) | 49.2 (45.1 to 49.4) |
| Deleted | seconds | lower | **6.9 (6.5 to 7.1)** | 10.9 (10.2 to 11.1) | 13.9 (13.3 to 14.2) | 21.1 (20.9 to 21.1) | 47.1 (46.9 to 47.3) | 51.0 (44.2 to 51.5) |
| **20,000 files of 0.3 to 16 KB, 8 processes** | | | | | | | | |
| Created, until all are stored | seconds | lower | 6.2 (6.1 to 6.2) | 9.5 (9.3 to 9.6) | 8.9 (8.6 to 9.1) | **5.9 (5.8 to 6.1)** | 38.2 (38.1 to 39.0) | 36.3 (29.9 to 37.2) |
| Read, nothing cached | seconds | lower | 4.56 (4.33 to 4.62) | 4.56 (4.32 to 4.73) | 5.2 (4.99 to 5.4) | **3.98 (3.93 to 4.96)** | 10.0 (10.0 to 10.2) | 10.2 (9.3 to 12.0) |
| Deleted | seconds | lower | **2.79 (2.72 to 2.80)** | 4.18 (4.16 to 4.22) | 3.19 (2.83 to 3.20) | 7.4 (7.3 to 7.6) | 17.7 (17.5 to 17.8) | 15.3 (12.3 to 18.7) |
| **Small changes and databases** | | | | | | | | |
| 4 KB written, each synced, 1 at a time | writes a second | higher | **1,878, 2,081** | 434, 702 | 878, 894 | 85, 135 | 1,243, 1,350 | 38, 41 |
| 4 KB written, each synced, 8 at once in one file | writes a second | higher | **1,482, 1,801** | 547, 829 | 1,153, 1,185 | 542, 623 | 1,228, 1,313 | 43, 49 |
| 4 KB read at random places, 4 at once | reads a second | higher | 17,329, 18,150 | **18,431, 19,638** | 11,794, 11,816 | 7,241, 7,391 | 9,866, 10,709 | 4,258, 4,406 |
| SQLite in WAL mode | inserts a second | higher | **1,164, 1,336** | 412, 431 | 376, 388 | 87, 88 | 495, 517 | 51, 124 |
| SQLite with a journal file, its default | inserts a second | higher | **138, 140** | 53, 56 | 104, 108 | 17, 24 | 81, 82 | 18, 30 |
| SQLite in WAL mode, alone | inserts a second | higher | **1,372, 1,524** | 362, 460 | 1,068, 1,073 | 61, 97 | 495, 512 | 47, 47 |
| MariaDB, 1 client | inserts a second | higher | **1,410, 1,520** | 463, 522 | 665, 951 | 102, 113 | 932, 1,028 | 22, 22 |
| MariaDB, 16 clients | inserts a second | higher | **5,806, 6,036** | 2,954, 3,085 | 3,703, 4,172 | 938, 999 | 4,162, 4,263 | 78, 79 |
| **Like a virtual machine**, bypassing the system's caches, 70% reads | | | | | | | | |
| 4 KB, one at a time | reads and writes a second | higher | **2,958 (2,905 to 3,105)** | 2,792 (2,731 to 2,853) | 1,833 (1,811 to 1,834) | 328 (268 to 346) | 2,210 (2,184 to 2,235) | 695 (691 to 712) |
| 4 KB, 16 at once | reads and writes a second | higher | **8,375 (8,251 to 8,514)** | 5,651 (5,601 to 5,663) | 5,888 (5,845 to 5,945) | 4,230 (4,070 to 5,781) | 2,205 (2,188 to 2,218) | 702 (693 to 805) |

The copies of the project were compared with the source, file by file, and had no differences. The SeaweedFS copies were stopped after 45 minutes, so they were not compared.

**Where SennitFS is ahead:** copying many small files into the storage and within it, and small synced changes, which also means databases and virtual machines. **Where it isn't:**

- **`rsync` with nothing to copy, repeated right after:** CephFS is faster. Its client is in the kernel and answers nearly everything from memory. The SennitFS mount is a program, and the kernel still asks it for the names in folders.
- **Small files with 8 processes:** with `"1s"` SennitFS is about even with CephFS. With `"0s"` it is slower at creating them. With one process SennitFS is ahead.
- **Deleting with `"0s"`:** MooseFS is faster with `rm -rf` of the PHP project, and with 8 processes.
- **Small synced changes with `"0s"`:** MooseFS and CubeFS, which don't flush, are mostly faster.
- **One large file:** all systems are about even in writing, because the network is the limit.

**What to know about these results:**

- **"Synced" means different things.** With SennitFS at `"1s"`, synced data is on two machines, and on their disks within about a second. MooseFS and CubeFS don't flush immediately either. CephFS flushes to the disks before it answers, which is slow on consumer SSDs. For small synced changes, the fair comparison with CephFS is therefore the `"0s"` column. We didn't look into what SeaweedFS does.
- **Files that no program syncs are stored a moment after they are closed.** With SennitFS this takes about 10 ms, and up to 0.3 s while very many files are being created. CephFS keeps them in memory for longer: with 8 processes its program ended after 3.7 to 4.0 s, and everything was stored after 5.8 to 6.1 s. The time for creating small files is therefore measured until all are stored, by unmounting for SennitFS and with `sync -f` for CephFS. MooseFS and CubeFS wait each time a file is closed, which is a large part of their difference from SennitFS. If the client dies, files that were not stored yet are lost. If you don't want that, mount SennitFS with `--sync`.
- **The other times stop when the program ends.** Where files are copied, CephFS may need a few more seconds to store them. SennitFS needs at most about 0.3 s more.
- **CephFS** had no disks of its own. It used a file of 70 GB on each server, through a loop device that bypasses the system's memory cache. Its metadata has 3 copies. Its client is in the kernel and had no memory limit; the clients of the others were limited to 3 GB.
- **SeaweedFS** ran with its defaults: three filers, each with its own LevelDB. With small files, most of its time goes into closing them and setting their owner and times, at 13 to 15 ms each.
- **MooseFS moves deleted files to a trash**, where they stay for 24 hours by default.
- **SennitFS stores identical content only once.** The files therefore had new content for each run, except where the test is a copy within the storage, because such a copy always has content that is already stored.
- **Results vary between runs.** The same version of SennitFS took between 93 and 103 s to copy the project in on the same morning. Treat differences of less than about 15% as even.
- **A client that stores no chunks** must fetch everything over the network, where reading 4 GB takes about 14 s at best. In tests with an earlier version this made no difference to databases, and little difference to small synced changes.
- **`"0s"` is slower mostly because of consumer SSDs.** A UPS that shuts the machines down protects against the same power loss without making writes slower: see [production.md](production.md).

### How safe the data is

**This table is based on settings, source code and documentation. Only SennitFS was tested for failures**: we did not make any machine, disk or master of the other systems fail. What was tested is in [testing.md](testing.md).

| | SennitFS | MooseFS Community | CephFS | CubeFS |
| --- | --- | --- | --- | --- |
| Metadata | a change is acknowledged once 2 of 3 masters have it | one master, which sends a log of changes to other machines | in the storage itself, with 3 copies as set here | a majority of 3 |
| The active master fails | another takes over automatically | you set one up by hand, from another machine's log | another takes over automatically | another takes over automatically |
| Flushed to the disk before a sync is answered, as set here | no, within about a second | no | yes | no |
| All machines lose power at the same moment | about the last second of changes can be lost, nothing with `"0s"` | the last changes can be lost | nothing that was synced is lost | the last changes can be lost |

SQLite and MariaDB were killed while writing, on all five systems. Each time the database was intact and had everything that had been reported as saved. This shows what happens when the program is killed, not when the storage fails.

### With many clients

Masters never wait for clients. How many changes a second they handle with up to 1,000 clients connected is in [design.md](design.md#keeping-metadata-in-memory).

## Folders with many files

A bucket with 1,032,000 files: 5,000 folders with 200 files each, and one with 32,000. The files are empty, as listing doesn't read them.

- **SennitFS:** a development version of 0.13 with three masters on the servers above, and the client on the fourth. The network is 2.5 Gbit/s. The NFS server runs on the machine of one of the masters.
- **Linux's own NFS server** has the same files on one of these servers, on ext4 on its SSD, with 8 threads. It is a single machine without copies.
- **Nothing is cached at the client** unless stated, so each test begins with a new mount. The servers had everything in memory. `rdirplus=force` is an [option of Linux's NFS client](nfs.md).

Times are in seconds, lower is better. Measured once each. **Bold marks the best result, and any within 3% of it.**

| Test | SennitFS, mount | SennitFS, NFSv4 | Linux's server, NFSv4 | SennitFS, NFSv4 with `rdirplus=force` | Linux's server, NFSv4 with `rdirplus=force` |
| --- | --- | --- | --- | --- | --- |
| `ls` of the 32,000 files | 0.34 | 0.38 | **0.22** | 0.49 | 0.41 |
| `ls -l` of the 32,000 files | **0.62** | 11.2 | 7.9 | 0.79 | 0.78 |
| `cd` into that folder and look at one file | 0.023 | 0.016 | **0.015** | 0.017 | 0.016 |
| `find` through all files by type | **11.3** | 19.2 | 18.0 | 15.6 | 17.9 |
| `find` by type, repeated right after | **0.89** | 3.9 | 3.0 | 3.9 | 3.0 |
| `find` through all files by size | **12.0** | 29.1 | 27.5 | 17.8 | 20.3 |

When Linux's server had nothing in memory either, as after a restart, its `find` by type took 37.7 seconds. SennitFS wasn't tested that way.

## What it writes to the disk

Measured with `test/wear.sh` on an ext4 filesystem of 512 GB. The figures are counted by the block device.

**Chunks**

| Chunk | `flush_every` | Stored per second | Bytes written per byte | Flushes per 1,000 |
| --- | --- | --- | --- | --- |
| 4 KiB | **"1s"** | 133,285 | 1.06 | 0.4 |
| | "0s" | 23,989 | 1.24 | 65 |
| 64 KiB | **"1s"** | 22,173 | 1.00 | 1.8 |
| | "0s" | 8,850 | 1.02 | 73 |
| 1 MiB | **"1s"** | 2,941 | 1.00 | 30 |
| | "0s" | 1,058 | 1.01 | 452 |

Compacting adds to this when files are deleted: a pack is rewritten once half of it is unused, or earlier when the disk is getting full.

**Metadata**, on one master, without a network, with 10 million files created one after another:

| Files | Files per second | Bytes written per file | Flushes per 1,000 files | On the disk per file | Memory |
| --- | --- | --- | --- | --- | --- |
| 2 million | 16,734 | 2,536 | 2.4 | 262 bytes | 603 MiB |
| 4 million | 15,528 | 5,258 | 4.3 | 244 | 604 MiB |
| 6 million | 12,134 | 5,034 | 4.2 | 239 | 604 MiB |
| 8 million | 15,563 | 6,058 | 5.0 | 229 | 604 MiB |
| 10 million | 15,291 | 6,335 | 5.4 | 231 | 604 MiB |

With 10 million files, finding a file by its path takes 0.16 ms, going through all chunks takes 8.5 s, and opening the metadata after a clean stop takes 0.03 s.

**For 100 million files** this means about 23 GB on each master, with the same memory. This is calculated from the figures above and was not tested. The bytes written per file continue to rise slowly, and random look-ups will need the disk more often.

## Memory of a mount

Empty files created through a mount, 10 in each folder, on the Mac in one container. The figures are all of the process's memory:

| | Memory |
| --- | --- |
| 400,000 files, the defaults | 590 MB |
| 900,000 files, the defaults: more metadata than the 512 MB the mount may keep | 775 MB |
| 200,000 files, with a minimum of 16 MB, a maximum of 64 MB and an age of 15 s | 390 MB |
| 200,000 files with the same settings, after 25 s in which only one folder was used | 101 MB |

The metadata alone takes about 400 bytes for each file and folder, and 600 once the mount knows where the content is. The rest is Go's own overhead and changes that are on their way to the masters.

## Space on the disks

A PHP project with its uploads, without `.git`: 162,687 files in 23,655 folders. Three quarters of the files are 4 KB or smaller, and the 376 files over 1 MB make up 63% of the bytes. The project was copied into an empty cluster of three servers, with 2 copies and the defaults, and measured with `du` after the cluster was stopped.

| | MB | Of the source |
| --- | --- | --- |
| **The source** | | |
| Bytes in the files | 3,694 | 100% |
| The files and folders on ext4, one copy | 4,200 | 114% |
| **In SennitFS, 2 copies, all three servers together** | | |
| Chunks | 2,606 | 71% |
| The indexes of the chunks on each disk | 25 | 0.7% |
| Metadata, on 3 masters | 202 | 5.5% |
| **Total** | **2,833** | **77%** |
| For comparison: 2 copies as files on ext4 | 8,400 | 227% |

- **Two copies in SennitFS take less space than the one source copy.** 28% of the content is duplicated and is stored only once, which leaves 2,660 MB. Compression halves that, to 1,303 MB for each copy.
- **Other content gives other results.** Photos, films and archives hardly get smaller when compressed. Without duplicated content either, 2 copies take twice the space.
- **Metadata** takes 67 MB on each master, about 360 bytes for each file and folder: 39 MB for the state and 28 MB for the log. The older part of the log is removed over time. This was measured just after the copy.
- **Deleted files** still take up space for an hour, and then for a while longer, until half of a pack is unused.

## Waiting for some of the copies

In a bucket with 3 copies, you can let a write wait for only 2 of them. The chunk servers then create the third copy afterwards. This was measured on three of the servers above, with an earlier version, by writing 2 GB in 2 files through a mount with `--sync`, two runs each:

| | 3 copies, waiting for all | 3 copies, waiting for 2 | 2 copies |
| --- | --- | --- | --- |
| Time | 14.8 and 14.9 s | **11.2 and 11.3 s** | 10.3 and 10.1 s |

Small files gain nothing from this: 20,000 files of 15 KB took about 125 s with any of the three.

## Moving chunks between servers

Measured on three of the servers above, with an earlier version and 163,100 chunks in 2 copies, about 10 GiB on each disk:

- **Draining a server** copied 162,827 chunks to the other servers in at most 202 s: 800 a second, about 50 MB/s.
- No chunk had too few copies at any time. A site served by these machines always answered within 0.08 s during the drain, and all files were unchanged afterwards.
