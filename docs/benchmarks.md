# Benchmarks

How SennitFS does beside four other filesystems on the same small servers, and then what it writes, stores and needs. Older figures are in the history of this file.

## Beside MooseFS, CephFS, CubeFS and SeaweedFS

- **Servers:** four, with 30 to 61 GB of memory, one consumer SATA SSD each, empty at the start of each system, and a storage network of 2.5 Gbit/s. They run other things too, so this is no clean laboratory. Each system had at most 8 GB of memory on each.
- **Client:** a mount on one of the four, which stores chunks as well. So some reads need no network, for all of them.
- **Copies:** two of the content. Three servers have the metadata, but for MooseFS, whose free edition has one master.
- **Versions:** SennitFS 0.9.0, MooseFS Community Edition 4.59.3, CephFS 20.2.0 with the kernel's client, CubeFS 3.6.0, SeaweedFS 4.60. None was tuned beyond what is said here.
- **SennitFS** was measured with both settings of `flush_every`. `"1s"` is the default: what is synced is on two machines, and on their disks within a second. With `"0s"` it is on their disks before the answer, so nothing synced is lost even if all machines lose power at once. CephFS does that too.
- **Files:** a PHP project of 123,407 files in 19,428 folders, 1.98 GB.

The middle of three runs, with the lowest and highest in brackets, or both of two. **Bold is the best, and what is within 3% of it.**

| Test | Unit | Better | SennitFS, `"1s"` | SennitFS, `"0s"` | MooseFS | CephFS | CubeFS | SeaweedFS |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| **The PHP project** | | | | | | | | |
| Copied in from a local SSD, `rsync` | seconds | lower | **96.7, 96.9** | **95.9, 97.2** | 748 | 277, 284 | 1,687 | stopped after 2,700, a third done |
| From one folder to another | seconds | lower | **106, 112** | **107, 114** | 756 | 340, 345 | 1,659 | stopped after 2,700 |
| `rsync` with nothing to copy, just mounted, so nothing cached | seconds | lower | **35.8, 36.2** | **35.8, 36.6** | 48.9 | 62.2, 62.4 | 108 | – |
| `rsync` with nothing to copy, once more right after, names and attributes cached | seconds | lower | 2.87, 2.99 | 2.80, 2.95 | 47.6 | **1.73, 1.74** | 74.0 | – |
| Clone of the folder | seconds | lower | 0.10 (0.03 to 0.22) | **0.09 (0.04 to 0.11)** | 0.18 (0.17 to 0.22) | not tried | has none | has none |
| `rm -rf` of a copy | seconds | lower | **29.9** | 57.2 | 49.0 | 367 | 252 | – |
| **One file of 4 GB** | | | | | | | | |
| Written | seconds | lower | 19.0 (18.4 to 19.2) | 18.5 (18.4 to 18.7) | 18.4 (17.0 to 18.4) | 19.5 (19.2 to 19.6) | **17.6 (17.5 to 17.8)** | 19.3 (18.4 to 19.8) |
| Read, nothing cached | seconds | lower | 11.9 (11.8 to 12.6) | **11.2 (11.1 to 12.0)** | 13.7 (13.1 to 14.6) | 13.9 (13.6 to 15.7) | 18.7 (18.6 to 19.1) | 16.0 (14.3 to 16.8) |
| **20,000 files of 0.3 to 16 KB, 1 process** | | | | | | | | |
| Made, until all are stored | seconds | lower | **7.8 (7.5 to 8.0)** | 9.6 (9.4 to 9.9) | 57.5 (54.8 to 61.7) | 15.3 (15.1 to 18.2) | 93.0 (92.9 to 95.2) | 217 (216 to 218) |
| Read, nothing cached | seconds | lower | **20.7 (19.9 to 22.7)** | **21.2 (20.5 to 21.6)** | 29.3 (28.6 to 32.0) | 40.1 (38.6 to 41.0) | 33.6 (33.2 to 34.1) | 49.2 (45.1 to 49.4) |
| Deleted | seconds | lower | **6.9 (6.5 to 7.1)** | 10.9 (10.2 to 11.1) | 13.9 (13.3 to 14.2) | 21.1 (20.9 to 21.1) | 47.1 (46.9 to 47.3) | 51.0 (44.2 to 51.5) |
| **20,000 files of 0.3 to 16 KB, 8 processes** | | | | | | | | |
| Made, until all are stored | seconds | lower | 6.2 (6.1 to 6.2) | 9.5 (9.3 to 9.6) | 8.9 (8.6 to 9.1) | **5.9 (5.8 to 6.1)** | 38.2 (38.1 to 39.0) | 36.3 (29.9 to 37.2) |
| Read, nothing cached | seconds | lower | 4.56 (4.33 to 4.62) | 4.56 (4.32 to 4.73) | 5.2 (4.99 to 5.4) | **3.98 (3.93 to 4.96)** | 10.0 (10.0 to 10.2) | 10.2 (9.3 to 12.0) |
| Deleted | seconds | lower | **2.79 (2.72 to 2.80)** | 4.18 (4.16 to 4.22) | 3.19 (2.83 to 3.20) | 7.4 (7.3 to 7.6) | 17.7 (17.5 to 17.8) | 15.3 (12.3 to 18.7) |
| **Small changes and databases** | | | | | | | | |
| 4 KB written, each synced, 1 at a time | writes a second | higher | **1,878, 2,081** | 434, 702 | 878, 894 | 85, 135 | 1,243, 1,350 | 38, 41 |
| 4 KB written, each synced, 8 at once in one file | writes a second | higher | **1,482, 1,801** | 547, 829 | 1,153, 1,185 | 542, 623 | 1,228, 1,313 | 43, 49 |
| 4 KB read here and there, 4 at once | reads a second | higher | 17,329, 18,150 | **18,431, 19,638** | 11,794, 11,816 | 7,241, 7,391 | 9,866, 10,709 | 4,258, 4,406 |
| SQLite in WAL mode | inserts a second | higher | **1,164, 1,336** | 412, 431 | 376, 388 | 87, 88 | 495, 517 | 51, 124 |
| SQLite with a journal file, its default | inserts a second | higher | **138, 140** | 53, 56 | 104, 108 | 17, 24 | 81, 82 | 18, 30 |
| SQLite in WAL mode, alone | inserts a second | higher | **1,372, 1,524** | 362, 460 | 1,068, 1,073 | 61, 97 | 495, 512 | 47, 47 |
| MariaDB, 1 client | inserts a second | higher | **1,410, 1,520** | 463, 522 | 665, 951 | 102, 113 | 932, 1,028 | 22, 22 |
| MariaDB, 16 clients | inserts a second | higher | **5,806, 6,036** | 2,954, 3,085 | 3,703, 4,172 | 938, 999 | 4,162, 4,263 | 78, 79 |
| **As a virtual machine does it**, past the caches of the system, 70% reads | | | | | | | | |
| 4 KB, one at a time | reads and writes a second | higher | **2,958 (2,905 to 3,105)** | 2,792 (2,731 to 2,853) | 1,833 (1,811 to 1,834) | 328 (268 to 346) | 2,210 (2,184 to 2,235) | 695 (691 to 712) |
| 4 KB, 16 at once | reads and writes a second | higher | **8,375 (8,251 to 8,514)** | 5,651 (5,601 to 5,663) | 5,888 (5,845 to 5,945) | 4,230 (4,070 to 5,781) | 2,205 (2,188 to 2,218) | 702 (693 to 805) |

Copies of the project were compared with the source, file by file, and had no differences. SeaweedFS's were cut off after 45 minutes, so they weren't.

**Where SennitFS is ahead:** copying many small files in and around, small synced changes, and so databases and virtual machines. **Where it isn't:**

- **`rsync` with nothing to copy, once more right after:** CephFS is faster. Its client in the kernel answers nearly everything from memory. SennitFS's mount is a program, which the kernel still asks for the names of folders.
- **Small files with 8 processes:** with `"1s"` it is even with CephFS, and with `"0s"` slower at making them. With one process it is ahead.
- **Small synced changes with `"0s"`:** MooseFS and CubeFS are mostly faster then, which don't flush.
- **One large file:** all are about even in writing. The network sets the time.

**What to know about these:**

- **Synced means different things.** SennitFS has it on two machines then, and on their disks within about a second. MooseFS and CubeFS don't flush at once either. CephFS flushes to the disks before it answers, which consumer SSDs are slow at. So for small synced changes the column `"0s"` is the fair one to compare it with. What SeaweedFS does wasn't looked into.
- **Files that nobody syncs are stored a moment after they are closed**, by SennitFS some 10 ms, and up to 0.3 s while very many are made. CephFS keeps them in memory for longer: its program ended after 3.7 to 4.0 s with 8 processes, and all was stored after 5.8 to 6.1 s. So making small files is measured until all are stored, for SennitFS by unmounting and for CephFS by `sync -f`. MooseFS and CubeFS wait at each close, which is a large part of the difference to them. What was on its way is lost if the client dies. SennitFS has `--sync` for who doesn't want that.
- **The other times end with the program.** For CephFS a few seconds of storing may come on top where files are copied. For SennitFS that is at most some 0.3 s.
- **CephFS** had no disks of its own but a file of 70 GB on each, with a loop device that goes past the system's memory. Its metadata has 3 copies. Its client is in the kernel and wasn't limited in memory; the others had 3 GB.
- **SeaweedFS** had its defaults: three filers, each with its own LevelDB. Most of its time with small files goes into closing them and setting owner and times, at 13 to 15 ms each.
- **MooseFS moves deleted files to a trash**, for 24 hours by default.
- **SennitFS stores the same content once.** So files had new content for each run, but where a copy within the storage is measured, as that is known content by nature.
- **Runs differ.** The same version of SennitFS copied the project in within 93 and 103 s on the same morning. Take differences under some 15% for even.
- **A client that stores nothing** has to get all over the network, which allows some 14 s at best for reading 4 GB. In an earlier version that made no difference to databases, and little to small synced changes.
- **`"0s"` is slower mostly because of consumer SSDs.** A UPS that shuts the machines down closes the same gap at no cost: see [production.md](production.md).

### How safe the data is

**From settings, source and documentation. Only SennitFS was tried**: no machine, disk or master of the others was made to fail. What was tried is in [testing.md](testing.md).

| | SennitFS | MooseFS Community | CephFS | CubeFS |
| --- | --- | --- | --- | --- |
| Metadata | a change counts once 2 of 3 masters have it | one master, a log of changes sent to others | in the storage itself, 3 copies as set here | a majority of 3 |
| The active master fails | another takes over by itself | one is set up by hand, from another machine's log | another takes over by itself | another takes over by itself |
| Flushed to the disk before a sync is answered, as set here | no, within about a second | no | yes | no |
| Power lost on all machines at once | about the last second of changes can be lost, nothing with `"0s"` | the last changes can be lost | nothing that was synced | the last changes can be lost |

SQLite and MariaDB were killed while writing, on all five. Each time the database was sound and had all that was said to be saved. That says something about the program that was killed, not about the storage failing.

### With many clients

Masters wait for no client. How many changes a second they do with up to 1,000 clients connected is in [design.md](design.md#keeping-metadata-in-memory).

## What it writes to the disk

`test/wear.sh`, on an ext4 filesystem of 512 GB, counted by the block device.

**Chunks**

| Chunk | `flush_every` | Stored per second | Bytes written per byte | Flushes per 1,000 |
| --- | --- | --- | --- | --- |
| 4 KiB | **"1s"** | 133,285 | 1.06 | 0.4 |
| | "0s" | 23,989 | 1.24 | 65 |
| 64 KiB | **"1s"** | 22,173 | 1.00 | 1.8 |
| | "0s" | 8,850 | 1.02 | 73 |
| 1 MiB | **"1s"** | 2,941 | 1.00 | 30 |
| | "0s" | 1,058 | 1.01 | 452 |

Compacting comes on top, when files are deleted: a pack is rewritten once half of it is unused, or less when the disk is getting full.

**Metadata**, on one master, without a network, 10 million files made one after another:

| Files | Files per second | Bytes written per file | Flushes per 1,000 files | On the disk per file | Memory |
| --- | --- | --- | --- | --- | --- |
| 2 million | 16,734 | 2,536 | 2.4 | 262 bytes | 603 MiB |
| 4 million | 15,528 | 5,258 | 4.3 | 244 | 604 MiB |
| 6 million | 12,134 | 5,034 | 4.2 | 239 | 604 MiB |
| 8 million | 15,563 | 6,058 | 5.0 | 229 | 604 MiB |
| 10 million | 15,291 | 6,335 | 5.4 | 231 | 604 MiB |

At 10 million, finding a file by its path takes 0.16 ms, going through all chunks 8.5 s, and opening after a proper stop 0.03 s.

**For 100 million files** that means about 23 GB on each master, with the same memory. That is worked out from the above and wasn't tried. The bytes written per file go on rising slowly, and random look-ups will need the disk more often.

## Memory of a mount

Empty files made through a mount, 10 in each folder, on the Mac in one container. All of the process's memory:

| | Memory |
| --- | --- |
| 400,000 files, the defaults | 590 MB |
| 900,000 files, the defaults: more than the 512 MB it may keep | 775 MB |
| 200,000 files, with 16 MB kept, 64 MB at most and an age of 15 s | 390 MB |
| 200,000 files with those settings, after 25 s in which one folder was used | 101 MB |

The metadata alone takes some 400 bytes for each file and folder, and 600 once it is known where the content is. The rest is what Go needs besides, and what is on its way to the masters.

## Room on the disks

A PHP project with its uploads, without `.git`: 162,687 files in 23,655 folders. Three quarters of the files have up to 4 KB, and 376 files over 1 MB make up 63% of the bytes. Copied into an empty cluster of three servers, with 2 copies and the defaults, and measured with `du` after a stop.

| | MB | Of the source |
| --- | --- | --- |
| **The source** | | |
| Bytes in the files | 3,694 | 100% |
| The files and folders on ext4, one copy | 4,200 | 114% |
| **In SennitFS, 2 copies, all three servers together** | | |
| Chunks | 2,606 | 71% |
| The lists of which chunks a disk has | 25 | 0.7% |
| Metadata, on 3 masters | 202 | 5.5% |
| **All of it** | **2,833** | **77%** |
| 2 copies as files on ext4 would be | 8,400 | 227% |

- **So two copies take less than the one they were made from.** 28% of the content is there more than once and is stored once: 2,660 MB are left. Compression halves that, to 1,303 MB for each copy.
- **Other content differs.** Photos, films and archives hardly get smaller, and without the same content twice, 2 copies take twice the room.
- **Metadata** takes 67 MB on each master, some 360 bytes for each file and folder: 39 for the state and 28 for the log, of which the older part goes in time. This was just after the copy.
- Deleted files keep their room for an hour and a while more, until half of a pack is unused.

## Waiting for some of the copies

A bucket with 3 copies can let a write wait for 2, with the third made by the chunk servers after it. On three of the servers above, with an earlier version, 2 GB in 2 files through a mount with `--sync`, two runs each:

| | 3 copies, all waited for | 3 copies, 2 waited for | 2 copies |
| --- | --- | --- | --- |
| Time | 14.8 and 14.9 s | **11.2 and 11.3 s** | 10.3 and 10.1 s |

Small files gain nothing by it: some 125 s for 20,000 of 15 KB with any of the three.

## Moving chunks between servers

On three of the servers above, with an earlier version and 163,100 chunks in 2 copies, some 10 GiB on each disk:

- **Draining a server** copied 162,827 chunks to the others in 202 s at most: 800 a second, some 50 MB/s.
- No chunk had too few copies at any time. A site served by these machines answered within 0.08 s throughout, and all files were the same afterwards.
