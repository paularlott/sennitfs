# Benchmarks

First how SennitFS does beside MooseFS and CubeFS on three small servers, then what was measured on one Mac. Older figures are in the history of this file.

## Beside MooseFS and CubeFS

On 30 December 2026, on the same three servers with the same scripts, one system after another:

- **Servers:** 30, 30 and 61 GB of memory, a SATA SSD with ext4 each, a storage network of 2.5 Gbit/s with a ping of 0.40 to 0.47 ms. They run other things too, so this is no clean laboratory.
- **Client:** a mount on the one with 61 GB, which stores chunks as well.
- **Versions:** SennitFS 0.4.0, MooseFS Community Edition 4.59.3, CubeFS 3.6.0.
- **Copies:** two of the content with each. SennitFS and CubeFS have the metadata on three machines, MooseFS on one, with a log of it sent to the other two.
- **Files:** a PHP project of 123,407 files in 19,428 folders, 1.98 GB.

Middle of the runs, with the lowest and highest in brackets. The best is in bold.

| Test | Unit | Better | SennitFS | MooseFS | CubeFS |
| --- | --- | --- | --- | --- | --- |
| **The PHP project** | | | | | |
| Copied in from a local SSD, `rsync` | seconds | lower | **102, 101**, two runs | 709 (696 to 712) | 1,910, one run |
| From one folder to another, just mounted | seconds | lower | **107** (105 to 107) | 718 (711 to 725) | 1,944, one run |
| The same, warm | seconds | lower | **104** (103 to 108) | 724, one run | stopped after 1,500 |
| `rsync` with nothing to copy, just mounted | seconds | lower | **37.6** (36.9 to 37.7) | 46 (46 to 47) | 134 (134 to 135) |
| The same, warm | seconds | lower | **9.5** (9.3 to 9.8) | 46 (46 to 49) | 133 (133 to 134) |
| Clone of the folder ² | seconds | lower | **0.03** (0.03 to 0.04) | 0.14 | has none that can be written to |
| `rm -rf` of a copy, one run each, just mounted and warm | seconds | lower | **30.9**, **29.5** ² | 46.6, 49.8 | 298, 299 |
| **One file of 4 GB** | | | | | |
| Written, content that doesn't compress ⁴ | seconds | lower | 18.0 (17.8 to 18.0) | **17.7** (16.7 to 19.7) | 18.0 (16.7 to 18.2) |
| Read, nothing cached ⁴ | seconds | lower | **7.4** (7.3 to 7.4) | 11.9 (11.8 to 12.2) | 18.5 (17.7 to 18.6) |
| **20,000 files of 0.3 to 16 KB, 1 process** ² | | | | | |
| Made | seconds | lower | **8.9** (8.6 to 9.2) | 47.7 (47.3 to 47.8) | 114.8 (114.3 to 118.9) |
| Read, nothing cached | seconds | lower | **19.7** (19.4 to 20.4) | 25.0 (24.9 to 25.6) | 37.6 (37.1 to 37.8) |
| Deleted | seconds | lower | **6.9** (6.8 to 6.9) | 13.5 (13.4 to 13.7) | 59.6 (57.5 to 59.9) |
| **The same, 8 processes** ² | | | | | |
| Made | seconds | lower | **6.1** (6.0 to 6.1) | 9.2 (8.8 to 9.6) | 36.6 (36.5 to 37.5) |
| Read, nothing cached | seconds | lower | **4.0** (3.9 to 4.2) | 4.6 (4.2 to 4.7) | 9.5 (9.4 to 9.5) |
| Deleted | seconds | lower | 2.5 (2.2 to 2.7) | **2.3** (2.2 to 2.4) | 17.2 (17.1 to 17.2) |
| **Small changes and databases, two runs, or four** | | | | | |
| 4 KB written, each synced ³ | writes a second | higher | **2,072, 2,351, 2,302, 1,224** | 995, 1,001 | 520, 1,144 |
| The same, 8 at once in one file ³ | writes a second | higher | **1,618, 1,825, 2,518, 2,148** | 1,337, 1,286 | 624, 1,021 |
| 4 KB read here and there, 4 at once ³ | reads a second | higher | 9,219, 7,918 | **14,379, 12,429** | 13,337, 6,808 |
| SQLite in WAL mode ³ | inserts a second | higher | **1,280, 1,165** | 411, 416 | 450, 390 |
| SQLite with a journal file, its default ³ | inserts a second | higher | **130, 127** | 110, 108 | 77, 71 |
| SQLite in WAL mode, alone ³ | inserts a second | higher | **1,774, 1,536** | 884, 904 | 501, 417 |
| MariaDB, 1 client ³ | inserts a second | higher | **1,904, 1,746, 1,669, 1,754** | 966, 894 | 923, 1,056 |
| MariaDB, 16 clients ³ | inserts a second | higher | **7,398, 7,403, 7,552, 7,624** | 4,402, 4,058 | 3,344, 3,462 |

² and ³: with `eddbe0c`, in which files have journals ([journals.md](journals.md)), on 31 December. The others with `54b4b6b`, before that. For ² the version just before journals gave the same within the spread, with 2.2 s for deleting with 8 processes. Why one of the four runs of 4 KB, each synced, gave only 1,224 isn't known. ⁴ With a mount of `a69f27b`, which sends the next part of a large file while the one before is recorded, and servers of `eddbe0c`. With both of `eddbe0c` writing took 19.0 s (18.9 to 19.8).

**Where SennitFS is ahead:** many small files, copies within the storage, clones, reading a large file, and small synced changes, so databases. **Where it is behind:** reading here and there, while writing a large file and deleting small files with 8 processes are about even.

**What to know about these:**

- **A file closed through SennitFS's mount is still on its way** for some 10 ms, unless a program syncs it or the mount has `--sync`. MooseFS and CubeFS wait at each close. That is a large part of the lead with small files, and a mount that dies loses what was on its way. Without that wait MooseFS took 6.0 ms a file instead of 6.9, and CubeFS 15.4 instead of 17.3. SennitFS with `--sync` took 6.2 ms a file on these servers with an earlier version.
- **A 4 GB file that compresses to half** SennitFS writes in 10.6 s and reads in 6.1 s. With compression off that is 17.5 and 7.5 s. For content that doesn't compress, turning it off gains next to nothing (17.6, 17.7 and 18.7 s to write, and 17.8, 18.0 and 18.0 s with it on). The other two weren't tried with such a file.
- **SennitFS stores the same content once.** So its files had new content for each run, but where a copy within the storage is measured, as that is known content by nature. Copying the project in when its content is there already took 92 and 95 s with `eddbe0c`, which was in the table before by mistake. With known content 4 GB are written in 6 s.
- **MooseFS moves deleted files to a trash**, for 24 hours by default.
- **Reading here and there** is mostly a question of how much of the 256 MB file fits in the memory of the mount. With `--content-cache-mb 512` instead of 128 SennitFS read 44,600 and 24,200 times a second in the same test. The other two weren't given more memory.
- **The client stores chunks as well**, with all three systems. With 2 copies on 3 machines two of three reads find one on their own machine, which needs no network. **With many servers, or a client that stores nothing, that is rare or never so.** For SennitFS that was measured with `a3eef21`, by emptying the client's own disk first. The other two weren't tried like that:

  | Test | Unit | Better | Stores chunks | Stores nothing |
  | --- | --- | --- | --- | --- |
  | 4 KB written, each synced, two runs | writes a second | higher | 2,403, 2,481 | 2,159, 2,148 |
  | The same, 8 at once in one file, two runs | writes a second | higher | 1,937, 2,427 | 1,574, 1,618 |
  | 4 KB read here and there, 4 at once, two runs | reads a second | higher | 11,196, 13,373 | 14,142, 12,426 |
  | SQLite in WAL mode, two runs | inserts a second | higher | 1,301, 1,305 | 1,173, 1,215 |
  | MariaDB, 1 client, two runs | inserts a second | higher | 1,632, 1,814 | 1,680, 1,670 |
  | MariaDB, 16 clients, two runs | inserts a second | higher | 7,273, 7,304 | 7,335, 7,273 |
  | 4 GB written, three runs | seconds | lower | 18.0 to 18.4 ⁵ | 20.2 to 20.5 |
  | 4 GB read, nothing cached, three runs | seconds | lower | 7.4 to 7.6 ⁵ | 15.3 to 15.6 |

  ⁵ With `e3a66e5`, the version before. Reading 4 GB takes 14 s at best over this network, so there it is the network that sets the time. While the client stored nothing its disk was still busy deleting what it had, which may have cost a little. Small files were read as fast as in the table with 8 processes (4.0 to 4.2 s) and slower with one (25.7 to 29.5 s).
- **Reading here and there is somewhat faster since then**, which wasn't measured on these servers yet: 16 KiB are compressed by themselves instead of 64, and a block is found and sent with less waiting ([design.md](design.md#reading)). On another server, with three servers of SennitFS and a mount in one container, a link of 2.5 Gbit/s with a ping of 0.51 ms simulated, a file of 256 MB, blocks of 4 KB and 4 readers, in reads a second:

  | | Better | Before | Now |
  | --- | --- | --- | --- |
  | **Client that stores nothing**, two runs | | | |
  | New file | higher | 6,366, 6,331 | **7,176, 7,187** |
  | Right after many small writes | higher | 4,148, 3,758 | 4,116, 3,956 |
  | Some 15 s later | higher | 3,860, 4,363 | **5,554, 5,654** |
  | **Client that is one of the three**, two runs and three | | | |
  | New file | higher | 9,338, 8,633 | **10,638, 10,796, 10,896** |
  | Right after many small writes | higher | 5,736, 5,751 | **6,231, 6,714, 6,884** |
  | Some 15 s later | higher | 6,244, 6,674 | **8,683, 8,862, 9,361** |

- **Letting a client read the chunk server's files itself** was tried and taken out again. It gave 15,114 to 15,501 reads a second in the row "new file" of a client that is one of the three, and nothing at all to others, so it mostly made this benchmark look better.

- **Synced means on two machines, for SennitFS, but not on their disks at that moment.** How long that takes, and what it means if all lose power at once, is in [journals.md](journals.md).
- **The network** carried 295 MB/s from the client to the other two in a bare test, so 4 GB can't be written there in under 14.6 s.
- **With chunks of 64 KiB**, before files had journals, SennitFS read 13,224 times a second here and there, and did 558 and 3,403 inserts in MariaDB, one run.
- **A clone can be used at once.** The masters make the records of its files in the background, which took 9 s, and do those that are asked for first.
- CubeFS's two runs of small changes differ a lot, and why wasn't looked into. Neither it nor MooseFS was tuned beyond what is said here.

### How safe the data is

**Only from settings, source and documentation. For MooseFS and CubeFS none of it was tried**: no machine, disk or master was made to fail. What was tried with SennitFS is in [testing.md](testing.md).

| | SennitFS | MooseFS Community | CubeFS |
| --- | --- | --- | --- |
| Metadata | a change counts once 2 of 3 masters have it | one master, a log of changes sent to others | a majority of 3 |
| The active master fails | another takes over by itself | one is set up by hand, from another machine's log | another takes over by itself |
| Content | 2 copies before a synced write is answered | 2 copies, passed from one server to the next | 2 copies, as set here |
| Flushed to the disk before a sync is answered, as set here | no, within about a second (`flush_every = "1s"`) | no | no |
| Power lost on all machines at once | about the last second of changes can be lost | the last changes can be lost | the last changes can be lost |
| SQLite and MariaDB killed while writing | sound, nothing lost that was said to be saved | the same | the same |

The last row was tried, with all three. It says something about the program that was killed, not about the storage failing.

### Beside 0.2.1

The same scripts on the same servers. The files were known content here for making and reading small files with 0.2.1.

| Test | Unit | Better | 0.2.1 | 0.4.0 |
| --- | --- | --- | --- | --- |
| Clone of the PHP project | seconds | lower | 13.1 | **0.04** |
| From one folder to another, just mounted | seconds | lower | 131 | **107** |
| Nothing to copy, just mounted | seconds | lower | **25 to 29** | 37 to 38 |
| 4 KB written, each synced | writes a second | higher | 411 | **590 to 603** |
| 4 KB read here and there | reads a second | higher | 1,194 | **7,895 to 9,257** |
| SQLite in WAL mode | inserts a second | higher | 64 | **384** |
| MariaDB, 1 client and 16 | inserts a second | higher | 332, 2,240 | **483 to 492, 3,067 to 3,140** |

The last four of 0.2.x are from an earlier run. Why nothing to copy took longer just after mounting isn't known.

### CephFS and SeaweedFS

From before, with other versions of SennitFS, for the same copy from one folder to another: CephFS took 149 s on hardware that isn't known here. SeaweedFS 4.59 with one filer was stopped after 90 s with 6,658 files, and with three filers copied 22,637 files in 1,311 s.

## Room on the disks

A PHP project with its uploads, without `.git`: 162,687 files in 23,655 folders. Three quarters of the files have up to 4 KB, and 376 files over 1 MB make up 63% of the bytes. Copied into an empty cluster of three servers, with 2 copies and the defaults, and measured with `du` after a stop.

| | MB | Of the source |
| --- | --- | --- |
| **The source** | | |
| Bytes in the files | 3,694 | 100% |
| The same with folders on ext4, one copy | 4,200 | 114% |
| **In SennitFS, 2 copies, all three servers together** | | |
| Chunks | 2,606 | 71% |
| The lists of which chunks a disk has | 25 | 0.7% |
| Metadata, on 3 masters | 202 | 5.5% |
| **All of it** | **2,833** | **77%** |
| 2 copies as files on ext4 would be | 8,400 | 227% |

- **So two copies take less than the one they were made from.** 28% of the content is there more than once and is stored once: 2,660 MB are left. Compression halves that, to 1,303 MB for each copy.
- **Other content differs.** Photos, films and archives hardly get smaller, and without the same content twice, 2 copies take twice the room.
- **Metadata** takes 67 MB on each master, some 360 bytes for each file and folder: 39 for the state and 28 for the log, of which the older part goes in time. This was just after the copy.
- **Smaller parts.** Each 16 KiB are compressed by themselves, for reading a little at a time. With 64 KiB, as it was before, the chunks took 2,502 MB, 4% less.
- Deleted files keep their room for an hour and a while more, until half of a pack is unused.

## On one Mac

18 cores and NVMe, with Linux in a container and **every server and the client on this one machine**. So there is no real network, the disk is faster than a SATA SSD, and the same run can differ by 40%. Take these for comparing one way with another only.

### With a delay on the network

`test/sync.sh`: a whole cluster in one container on the Mac, two copies, 1 MiB chunks, one mount, and 0.2 ms added each way, so a round trip takes 0.43 ms. Means of three runs of 3 s each, in turn with the build before (`9bda679`).

| A second | Before | Locks kept by the mount, small changes in the log | Round trips each, before and now |
| --- | --- | --- | --- |
| 4 KB, each synced | 624 | **902** | 3, 2 |
| The same by 8 at once in one file | 888 | 1,217 | |
| SQLite in WAL mode, inserts | 93 | **736** | about 21, 2 |
| SQLite with a journal, inserts | 71 | 188 | about 29, not counted since |
| SQLite in WAL mode, alone (`locking_mode=exclusive`) | 566 | 825 | 3, 2 |
| MariaDB, inserts, 1 client | 591 | 878 | |
| MariaDB, inserts, 16 clients | 4,484 | 6,245 | |

- A lock and an unlock were two round trips each: one to the active master, and one from there to another. SQLite in WAL mode asks for six for each insert.
- Two round trips are the least for a change that a majority of the masters has to have, as long as clients talk to the active one.
- Disks of real servers aren't in this. It has to be measured there.

### Compression

The project's folder without `.git` and some large parts, 110,937 files with 815 MB, on the Mac in one container with 2 copies, the mount behind a link of 2.5 Gbit/s. Two runs each:

| | without | with S2 |
| --- | --- | --- |
| Copy the folder in | 18.4 and 18.3 s | 17.7 and 18.2 s |
| Read it all, nothing cached | 15.5 and 15.7 s | 14.9 and 16.4 s |
| Write 300 MB of code in one file | 2.2 and 2.2 s | **1.4 and 1.4 s** |
| Read that | 1.0 and 1.0 s | **0.7 and 0.7 s** |
| Write 300 MB of noise | 2.1 and 2.1 s | 2.1 and 2.1 s |
| Read that | 1.0 and 1.0 s | 1.0 and 1.0 s |
| On the disks for the folder, both copies | 1,490 MB | **652 MB** |

Small files take as long as before, as it isn't the network that holds them up. Large ones that get smaller gain about a third.

Before choosing, all 162,687 files of the project, 3.7 GB, in chunks as SennitFS makes them, on one core of the Mac:

| | zstd, fastest | S2 |
| --- | --- | --- |
| Chunks up to 64 KB, 591 MB | to 36%, 406 MB/s | to 45%, 1,185 MB/s |
| Larger ones, 3,104 MB | to 57%, 1,039 MB/s | to 61%, 2,353 MB/s |

zstd would save about 0.2 GB more of the 3.7, at less than half the speed.

### Waiting for some of the copies

A bucket with 3 copies can let a write wait for 2, with the third made by the chunk servers after it. **On the three servers** with `6b3cfd2`, 2 GB in 2 files through a mount with `--sync`, two runs each:

| | 3 copies, all waited for | 3 copies, 2 waited for | 2 copies |
| --- | --- | --- | --- |
| Time | 14.8 and 14.9 s | **11.2 and 11.3 s** | 10.3 and 10.1 s |

Small files gain nothing by it: some 125 s for 20,000 of 15 KB with any of the three.

### Memory of a mount

Empty files made through a mount, 10 in each folder, on the Mac in one container. All of the process's memory:

| | Memory |
| --- | --- |
| 400,000 files, the defaults | 590 MB |
| 900,000 files, the defaults: more than the 512 MB it may keep | 1,049 MB |
| **The same with Go cleaning up more often, as a mount does now** | **775 MB** |
| 200,000 files, with 16 MB kept, 64 MB at most and an age of 15 s | 390 MB |
| The same after 25 s in which one folder was used | 101 MB |

The metadata alone takes some 400 bytes for each file and folder, and 600 once it is known where the content is. The rest is what Go needs besides, and what is on its way to the masters. Making the 900,000 took 67 s, and 69 s with Go cleaning up more often.

### What it writes to the disk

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

What was there before, flushing before each answer, 4 KiB: Badger 1,838 a second, 34 bytes per byte and 1,143 flushes per 1,000; plain files 1,348, 36 and 1,915.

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

Badger, as it was before, flushing before each answer, at 500,000 files: 10,500 files per second, 6,650 bytes written, 72 flushes per 1,000 files and 1,145 bytes kept for each.

### Moving chunks

In one container on the Mac, 3 chunk servers of which one is new, `balance_mbps = 500`, and each flush of a disk made 5 ms longer, as a consumer SSD may take. One run each, except for the last row, with 2:

| Chunks of | A flush for each chunk | One for up to 256 |
| --- | --- | --- |
| 16 KB, 30,000 files | 551 a second, 8.8 MB/s | **5,299 a second, 84.8 MB/s** |
| 1 MB, 1,200 files | 188 and 190 MB/s | 95 and 286 MB/s |

The time has up to 3 s in it until a round begins, and with 95 MB/s it took two rounds. On the three servers, with a flush for each, a balancing took 16 minutes at some 21 MB/s, at times 5 MB/s.

On the three servers since then, with 163,100 chunks in 2 copies, some 10 GiB on each disk, one run each:

| | Chunks | Took | A second |
| --- | --- | --- | --- |
| Draining a server: copying to the others | 162,827 | up to 202 s | 800 or more, some 50 MB/s |
| Then taking its own copies off the list | 162,827 | some 285 s | some 600 |
| Evening out, asked for right after it came back | 163,100 | up to 402 s | 400 or more |

No chunk had too few copies at any time, a site served by these machines answered within 0.08 s throughout, and all files were the same afterwards.

**Evening out wrote next to nothing here**, so its speed says nothing about disks. A copy taken off the list stays on its disk for 10 more minutes (`delete_wait`). The server came back within that time, so its disk still had the chunks: they were sent and compared, but only a short note was written for each. That is also why `sennit status` showed that disk with all its chunks a minute after the start, and the disk they went off with all of its until after the end.
