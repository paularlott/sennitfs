# Benchmarks

All but [the part on three servers](#on-three-small-servers) on one Mac (18 cores, NVMe) in December 2026, with Linux in a container (OrbStack) and **every server and the client on this one machine**. So there is no real network between them, and the disk is faster than the SATA SSDs this is meant for. Other work was going on, and the same run can differ by 40%. **Take the figures as what the software can do, not as what the four servers will.**

## Many small files

`test/tree.sh` copies a folder in with 8 `cp` at once, drops the kernel's caches, and then runs `rsync -a` from there to another folder on the same storage. Content, names, owner, mode and time are compared at the end.

| Through the Linux mount | Copied in, 8 at once | One rsync | 8 rsyncs at once |
| --- | --- | --- | --- |
| A real PHP project: 162,687 files in 23,655 folders, 3.5 GiB | 28 s | **54 s and 53 s** | 37 s |
| 400,000 made-up files of 1 to 4 KiB, 100 in a folder | 28 s | **88 s** | **48 s** |

| The first 12,000 files of that project, files per second | Copied in, 8 at once | One rsync |
| --- | --- | --- |
| Mount | 5,925 | 4,100 |
| NFSv3 | 808 | 705 |
| NFSv4.0 | 825 | 632 |

For comparison, one rsync of either tree takes about 4 s within the memory of the same machine.

- **400,000 files in under a minute** is reached with several rsyncs at once, and not with one.
- For CephFS, see [the servers](#on-three-small-servers).
- One rsync makes some 18 calls for each file, one after another, and that is what limits it. The masters and disks have room to spare, so **several at once are faster**.
- These were with room for all metadata in the mount's memory. With too little for the tree, rsync is slower: 134 s instead of 82 s for the 400,000, measured one after the other. See [memory](#memory-of-a-mount).
- Over a 2.5 Gbps network, all that is written goes out twice, for two copies. For the 3.5 GiB of the first tree that alone is about 25 s.

## Databases

`test/db.sh`: a whole cluster in one container, two copies, and a mount. A second build ran just before or after, as other work was going on. Each figure is one run of 3 to 5 s.

| A second, 1 MiB chunks | Before layers (`fcbbfd6`) | With them |
| --- | --- | --- |
| 4 KB written somewhere in 256 MB, each synced | 183 | **2,410** |
| The same by 8 at once in one file | 158 | 1,585 |
| MariaDB, inserts, 1 client | 295 | **2,222** |
| MariaDB, inserts, 16 clients | 2,608 | **12,146** |
| SQLite, inserts | 329 | 306 |
| MB the chunk servers wrote in the first test | 2,343 | 101 |

- The container's own disk did 1,349 and 2,344 of the first in the two runs, so take these as rough.
- **Over a real network it will be less**, as each synced change then waits for a few round trips. That wasn't measured.
- **Eight at once in one file aren't faster than one**: the kernel lets one `fsync` of a file go on at a time.
- **SQLite asks for several file locks for each change**, and each went through the masters then. `PRAGMA locking_mode=exclusive`, for one program alone, does without.
- 0.2.0 again as it was finished, with nothing else running, so not to be compared with the table: 3,041 synced writes a second, MariaDB 2,577 with 1 client and 18,692 with 16, SQLite 423, and 1,918 with `locking_mode=exclusive`.
- Small files cost the same as before: 40,000 files copied in with 8 `cp` at once took 2.26 s with 0.1.0 and with 0.2.0, and `rsync -a` of them to another folder 6.76 and 6.78 s (means of three runs each, in turn, on the Mac).
- MariaDB and SQLite were killed while writing. All they had said was saved was there, and their own checks found nothing wrong.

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

## On three small servers

Measured by another session on Paul's own machines in December 2026, the first with commit `9bd83f3`. The client was one of them, a Ryzen 5 5500U, over 2.5 Gbps with a ping of 0.45 ms. The first had too little memory for the metadata of two copies of the real project, which has 163,000 files and 24,000 folders.

| Through the Linux mount | Time |
| --- | --- |
| 400,000 made-up files copied in, 8 at once | 111 s |
| The same, one rsync, and 8 at once | 322 s, 173 s |
| The real project with `.git`, 163,019 files, 9.4 GB: one rsync | 300 s |
| **The same without `.git`** | **150 s**, or 213 s just after mounting |
| One file of 4 GB, written and read | 22.7 s, 40.4 s |

**Commit `3743ff0`**, a fresh cluster, no difference in content:

| Through the Linux mount | `9bd83f3` | `3743ff0` |
| --- | --- | --- |
| One file of 4 GB, written | 22.7 s | 22.0 s |
| The same, read | 40.4 s | **10.9 s** |
| `.git` alone, one rsync just after mounting | 78.6 s, with timing on | **20.6 s** |
| **The real project without `.git`**, just after mounting | 213 s, with timing on | **150 s and 152 s** |
| The same, warm | 150 s | 148 s and 150 s |
| The same, nothing to copy | 61 s, with `.git` | 120 to 122 s |

**Commit `9f7d2d1`**, the same cluster as for `3743ff0`, the real project without `.git`, 162,687 files, one `rsync -a`, two rounds. The mount had room for all metadata:

| Through the Linux mount | `3743ff0` | `9f7d2d1` |
| --- | --- | --- |
| To a new folder, just after mounting | 150 s and 152 s | **147 s and 141 s** |
| The same, warm | 148 s and 150 s | **133 s and 130 s** |
| Nothing to copy, just after mounting | 120 s | **44 s and 45 s** |
| The same, warm | 120 to 122 s | **10.8 s**, twice |

- With too little memory for both copies, nothing to copy took 46 s just after mounting and 41 s and 43 s warm.
- The mount used at most 1.4 GB of memory for a copy just after mounting and a warm one.
- All contents were right. **In one of the four copies one folder had the wrong time**, that of the copying: see [testing](testing.md#found-on-the-servers). `b27e83c` mends a cause of that.

### Beside CephFS and SeaweedFS

Paul's own command for a new version of the project, from one folder on the storage to another: `rsync -ahW --chown 33:33`, leaving out `.git`, `.gitignore`, `.htaccess`, `node_modules`, instances and caches. On the servers that is 123,407 files in 19,428 folders, 1.98 GB.

| | To a new folder | Nothing to copy |
| --- | --- | --- |
| **Sennit `b27e83c`**, just after mounting | 105, 108 and 105 s | 36 and 35 s |
| **Sennit `b27e83c`**, warm | 98, 107 and 103 s | 8.6 and 8.5 s |
| CephFS, measured by Paul | 149 s | not measured |
| SeaweedFS 4.59, one filer | stopped after 90 s with 6,658 files: about 28 min, **estimated** | not measured |

- **CephFS:** the number of files it copied isn't known, nor on what hardware, so this isn't a strict comparison.
- **Sennit:** all six copies had no difference in content, time (of folders too), mode or owner. The servers were being upgraded with something else during some of it. The mount used at most 1.3 GB for a copy just after mounting and a warm one.
- **SeaweedFS** ran on the same three servers and disks, with two copies, no fsync and the mount's defaults. It isn't slow at everything: 4 GB were written in 18.8 s and read in 10.2 to 11.6 s, where Sennit took 22.0 s and 10.9 s with `3743ff0`.
- With three filers, each with its own store, it was slower still: 22,637 files took 1,311 s. A filer that doesn't own a path passes the change on, and waits for it to come back.
- Paul stopped it there. **Not tried:** filers that share a database, which should not have that wait, and any tuning but `-writebackCache`, which took a short trial from 63 to 114 files a second.

With `flush_every = "0s"` for masters and chunk servers and commit `9bd83f3`, the real project without `.git`, one run each, and no difference in content:

| | Time | Flushes per SSD | Written per SSD |
| --- | --- | --- | --- |
| Copied in from ext4 | 244 s | 247,000 to 315,000 | 4.5 to 4.8 GB |
| One rsync, just after mounting | 195 s | 70,000 to 178,000 | 0.7 to 1.1 GB |
| One rsync, warm | 203 s | 180,000 to 271,000 | 1.9 to 2.4 GB |

With "1s" the last two took 213 s and 150 s, on an older, fuller cluster and, for the 213 s, with timing on. So warm it was faster with "1s", and just after mounting one run each is too few to tell. Flushes with "1s" weren't reported.

## Large files

One file of 1,000 MB read through a mount on the Mac, everything in one container, with 0.2 ms added to each packet to be a little like a network. One run each:

| | Time | Questions to the master |
| --- | --- | --- |
| Before | 8.5 s | 2,000 |
| Now | 0.64 s | 10 |

The mount asked the master for every 128 KiB where they are, and fetched little at once. Now it asks for 256 pieces at once, keeps the answer until the file changes, and fetches up to 8 chunks ahead when a file is read in order. On the servers it made reading 4 GB about 3.7 times as fast.

## Many small files, read for the first time

20,000 files of 0.3 to 16 KB in 1,000 folders, on the Mac in one container without added delay, through a new mount and with the kernel's cache emptied:

| | Before | Now |
| --- | --- | --- |
| All files of 60 folders, in random order, one after another | 0.21 ms a file | **0.16 ms** |
| Questions where 1,200 files are | 1,200 | 180 |
| The whole tree in order | 1.94 s | 1.91 s |
| 500 files in as many folders | as before | as before |

A file read for the first time takes about one round trip for its name, one for where it is, and one for its content. The second one is now mostly saved. So on a network it is worth more: about 40% less time where a round trip took 3 ms. Averages of 5 runs, and 8 for the tree. Not measured on the servers. Read again, files come from memory.

All 20,000 in random order, 16 at once, took 1.0 s. One file of 400 MB took 0.3 to 1.0 s with an added delay, and the three chunk servers sent 142, 156 and 121 MB of it.

## Moving, deleting

The same tree through a mount, on the Mac, no added delay: moving it to another name in the bucket took 2 to 4 ms, however much is in it. `sennit clone` took 0.5 s, `cp -a` 4.4 to 5.0 s, and `rm -rf` 3.6 to 4.6 s: 0.2 ms a file, each waited for. On a network each takes two round trips more.

## Compression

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

Before choosing, all 162,687 files of the project, 3.7 GB, in chunks as Sennit makes them, on one core of the Mac:

| | zstd, fastest | S2 |
| --- | --- | --- |
| Chunks up to 64 KB, 591 MB | to 36%, 406 MB/s | to 45%, 1,185 MB/s |
| Larger ones, 3,104 MB | to 57%, 1,039 MB/s | to 61%, 2,353 MB/s |

zstd would save about 0.2 GB more of the 3.7, at less than half the speed.

## Waiting for some of the copies

A bucket with 3 copies can let a write wait for 2, with the third made by the chunk servers after it. On the Mac in one container, with the mount behind a link of 1 Gbit/s and nothing to hold up the servers among themselves, `--sync`, two runs each:

| | 3 copies, all waited for | 3 copies, 2 waited for | 2 copies |
| --- | --- | --- | --- |
| 400 MB in 8 files | 13.5 and 13.5 s | **9.2 and 9.2 s** | 9.2 and 9.1 s |
| 6,000 files of 8 KB | 3.5 and 3.5 s | 3.7 and 3.9 s | 3.5 and 3.3 s |

- **Large files** take as long as with 2 copies, as that is what the client sends.
- **Small ones** gain nothing here, and lose a little: the link isn't what holds them up, and all shared one machine's processors with the copies being made.
- Without the limit, the third copies of 4,000 small files and of 200 MB were there within about a second of the end.

**On the three servers** with `06d1b33`, links of 2.5 Gbit/s, two runs each through a mount with `--sync` on seawolf, which is also one of the three chunk servers. New random content each time:

| | 3 copies, all waited for | 3 copies, 2 waited for | 2 copies |
| --- | --- | --- | --- |
| 2 GB in 2 files, `cp` | 15.0 and 15.2 s | **13.0 and 12.9 s** | 10.6 and 10.4 s |
| Sent by seawolf meanwhile | 4.0 GB | 3.3 and 3.4 GB | 2.7 and 2.8 GB |
| 20,000 files of 15 KB, `rsync -aW` | 126.8 and 128.5 s | 126.0 and 125.8 s | 124.8 and 123.7 s |

- **Large files: about 14% less time.** seawolf sent some 260 MB/s in all of these, so its link was most likely the limit.
- **It isn't as fast as 2 copies there**, because seawolf passes on some third copies as a chunk server, over the same link. With three machines, two of three chunks have a copy on it, and it is asked for half of those: 0.67 of the 2 GB, which is what it sent more than with 2 copies. A client that isn't a chunk server doesn't have this. Changed since: see below.
- **Small files: no real difference.** These took 6.2 ms each with any bucket, as `--sync` has rsync wait for each file. Without it, as a mount is by default, copies are many times as fast.
- The third copies were there when the command ended.

**Third copies are no longer fetched from the machine that writes**, if another has the chunk. On the Mac, with the mount and one of three chunk servers behind the same link of 1 Gbit/s, 400 MB in 8 files, two runs each:

| | 3 copies, all waited for | 3 copies, 2 waited for | 2 copies |
| --- | --- | --- | --- |
| `06d1b33` | 9.2 and 9.1 s | 7.4 and 7.5 s | 6.3 and 6.3 s |
| With the change | 9.4 and 9.1 s | **6.3 and 5.9 s** | 6.2 and 6.0 s |

For 200 MB written, that machine sent 265 MB instead of 337.

**On the three servers** with `6b3cfd2`, the same test as above, 2 GB in 2 files, two runs each:

| | 3 copies, all waited for | 3 copies, 2 waited for | 2 copies |
| --- | --- | --- | --- |
| Time | 14.8 and 14.9 s | **11.2 and 11.3 s** | 10.3 and 10.1 s |
| Sent by seawolf | 4.0 GB | 2.7 GB | 2.7 GB |

That is 24% less than waiting for all, and 13% less than with `06d1b33`. seawolf now sends no more than with 2 copies. Why a second is left hasn't been looked into.

## Nothing to copy

`rsync -a` of 20,000 files in some 2,900 folders to a copy that is there already, on the Mac in one container with 0.2 ms added to each packet. One run each:

| | `9bd83f3` | `3743ff0` | Now |
| --- | --- | --- | --- |
| Warm | 11.2 s | 11.3 s | **0.25 s** |
| Just after mounting | 112 s | not measured | **10.1 s** |

The mount asked the master for each folder it listed, also when it knew all of it, and for each file of the copy by itself. Now it lists from memory what it knows, asks for a whole folder when a second name in it is looked for, and lists folders ahead for a program that goes through a tree. On the servers it went from 120 s to 10.8 s warm, and to 44 s just after mounting, for 162,687 files.

## Making folders

One `rsync -aW` of 20,000 files of 1 to 31 KiB in 3,369 folders, from one folder of the mount to another, on the Mac in one container with 0.2 ms added to each packet:

| | `b27e83c` | Folders made in memory |
| --- | --- | --- |
| From memory to the mount, one run | 17.2 s | **5.0 s** |
| From the mount to the mount | 15.9, 16.1 and 16.7 s | **6.9, 6.2 and 6.4 s** |
| 8 at once, one run | 3.8 s | 2.9 s |

Before, 13 s of it was waiting for the masters to make folders, 3.9 ms each and one after another. Now that is 0.01 s in all. What is left is mostly the many calls rsync makes for each file.

**On the servers it helped little.** `a70088d` with the project as for `b27e83c`, 123,407 files, on a new and empty cluster. All six copies were right.

| Through the Linux mount | `b27e83c` | `a70088d` |
| --- | --- | --- |
| To a new folder, just after mounting | 105, 108 and 105 s | **144, 150 and 115 s** |
| The same, warm | 98, 107 and 103 s | 113, 108 and 109 s |
| Nothing to copy, just after mounting | 36 and 35 s | **24 and 23 s** |
| The same, warm | 8.6 and 8.5 s | 8.7 and 8.9 s |
| Most memory of the mount | 1.2 to 1.3 GB | 0.9 to 1.0 GB |

**It was the cluster, not the mount.** Both mounts one after the other on the same new cluster, in the order old, new, new, old, old, new, all 12 copies right:

| | `b27e83c` | `a70088d` |
| --- | --- | --- |
| Just after mounting | 147.5, 123.6 and 124.6 s | 153.2, 114.5 and 117.7 s |
| Warm | 110.0, 111.5 and 111.1 s | 108.7, 106.9 and 107.2 s |
| Waiting for folders to be made, in a warm copy | 25.8 s | 0.6 s |

- In the first copy with each, the masters took twice as long for a change as later. Why isn't known, nor why this cluster is a little slower than the one before.
- Making folders in memory saves 25 s of waiting there and only 3 to 4 s of the whole, as rsync makes folders in one process and files in another.
- **Most of a warm copy isn't spent in the mount's own code**: 38 of 107 s. A copy is 3 million requests of rsync to the file system, 25 for each file, and the way of each through the kernel and back costs more than answering it. The disks were 1 to 2% busy, and the network had 10 MB/s.
- On the Mac the real project went from 121 to 92 s just after mounting, one run each, side by side.

### Writing all files again over a copy

31efc6c replaces files in the mount's memory first. The same 123,407 files over the copy that was there, with rsync's `--ignore-times`, on the same cluster:

| | a70088d | 31efc6c |
| --- | --- | --- |
| Just after mounting | not run | 138.3 s |
| Again, same mount | 426.5 s | 145.1 and 145.5 s |
| Copy to a new folder, just after mounting | 153.2, 114.5 and 117.7 s | 103.6 s |
| The same, warm | 108.7, 106.9 and 107.2 s | 102.6 s |

- All copies were right: content, times, modes and owners compared, no file missing or left over.
- What was written was the same as before, so the chunk servers had all of it already. With other content there is more to store, with either version.
- The active master was on another machine with 31efc6c than with a70088d, so the figures for new copies don't show that those got faster, only that they didn't get slower.
- The mount's memory grew with each of the three: 669, 903 and 1,171 MB at most. On the Mac, with 10,000 files and a metadata cache of 16 MB at most, it grew from 89 to 166 MB in the first 12 and by 2 MB in the next 8. So it levels off there. Where it does with the defaults and this many files wasn't measured.

On the Mac, one container with the whole cluster, one run each:

| 5,000 files of 1 to 31 KiB written again | Before | After |
| --- | --- | --- |
| Just after copying them | 4.3 s | 1.2 s |
| Just after mounting | 5.4 s | 1.8 s |

| 2,000 files, with a delay added to the network | Before | After |
| --- | --- | --- |
| Just after copying them | 34.4 s | 0.6 s |
| Just after mounting | 39.4 s | 4.8 s |

The delay there is much larger than between the NUCs, so the gain is too.

**Fewer requests for each file** were tried as well: 4 of about 19 that rsync waits for can be left out. A copy took about 2% less time, which is within what runs differ by, and one of the changes made closing a file no longer wait for its locks to be given up. So it was left as it is.

2 GB overwritten with other data were given back after 18 to 24 minutes, 3.35 of 4.0 GB on the disks. The rest is probably in packs that aren't worth rewriting yet.

## Copying with sennit clone

The command was called `sennit cp` when these were measured, and it asked the masters itself with the cluster key. For what checking a user's permissions adds, see the end of this section.

39,900 files of 0.3 to 40 KB in 6,370 folders, 480 MiB, from one folder to another on the Mac, in one container with 5 processors and no delay added:

| | Time |
| --- | --- |
| `rsync -aW --chown 33:33` through the mount, two runs | 14 and 12 s |
| `sennit clone --chown 33:33`, three runs | **1.4, 1.2 and 1.3 s** |
| `sennit clone` again, nothing to copy | 0.3 s |
| `sennit clone --all` over the copy | 1.6 s |

rsync found no difference between its own copy and that of `sennit clone`.

**The real project**, with the excludes of [the servers' runs](#beside-cephfs-and-seaweedfs): 123,407 files in 19,428 folders. Also on the Mac, in the same kind of container:

| | Time |
| --- | --- |
| `sennit clone --chown 33:33`, three runs | **4.8, 4.5 and 4.4 s** |
| `sennit clone` again, nothing to copy | 0.9 s |
| `rsync -aW --chown 33:33` through the mount, two runs after those | 42 and 41 s |

rsync found no difference between its copy and those of `sennit clone`, in names, owner, mode and time for one of them, and in content as well for another.

**On the three servers** with `8c1107d`, the same project and excludes, two copies of each chunk. The command ran on seawolf, which was also the active master:

| | Time |
| --- | --- |
| `sennit clone --chown 33:33`, three runs | **12.8, 11.2 and 11.3 s** |
| `sennit clone` again, nothing to copy | 3.9 s |
| `rsync -aW --chown 33:33`, the mount idle for an hour before | 146 s |
| The same, straight after | 114 s |

- By content, owner, mode and time, rsync found no difference between its first copy and each of the three, nor between the original outside Sennit and the first.
- No disk space was used for content: the number of chunks was the same before and after.
- The active master used 22 to 25 s of processor time for a copy, about two processors, the others 7 to 15 s.
- Not tried there: another machine than that of the active master, `--delete`, and a master failing meanwhile.

**With permissions checked** by the mount, on the Mac, 40,000 files of up to 11 KB in 4,050 folders, 223 MiB, three runs each:

| | Time |
| --- | --- |
| Root, through the mount | 1.1, 0.9 and 1.0 s |
| An ordinary user, through the mount | 0.9, 1.0 and 1.0 s |
| `demo:s demo:k`, with the cluster key and nothing to check | 0.9, 1.0 and 0.9 s |
| Again, nothing to copy, either user | 0.2 s |

So checking costs nothing that can be seen here.

**The same on the three servers** with `2a3dd53`, the project and excludes as above, 123,407 files. The command ran on seawolf, and asgard was the active master:

| | Time |
| --- | --- |
| Root, `--chown 33:33`, through the mount, three runs | **9.3, 8.2 and 8.4 s** |
| User 33 without capabilities, through the mount | 8.1 s |
| `test:f3/a test:f3/ck1 --chown 33:33`, with the cluster key | 8.3 s |
| Again, nothing to copy, root and user 33 | 2.2 and 2.3 s |

- By owner, mode, size and time, rsync found no difference between an earlier copy and each of the five. Content was compared for one of them, without a difference.
- The mount used about 12 to 13 s of processor time for a copy, and 71 MB of memory at most.
- It was faster than with `8c1107d`, 11.2 to 12.8 s. Both the version and the active master were others, seawolf itself then, so it isn't known which of them did it.
- Not tried there: `--delete`, and from inside a container.

## Memory of a mount

Empty files made through a mount, 10 in each folder, on the Mac in one container. All of the process's memory:

| | Memory |
| --- | --- |
| 400,000 files, the defaults | 590 MB |
| 900,000 files, the defaults: more than the 512 MB it may keep | 1,049 MB |
| **The same with Go cleaning up more often, as a mount does now** | **775 MB** |
| 200,000 files, with 16 MB kept, 64 MB at most and an age of 15 s | 390 MB |
| The same after 25 s in which one folder was used | 101 MB |

The metadata alone takes some 400 bytes for each file and folder, and 600 once it is known where the content is. The rest is what Go needs besides, and what is on its way to the masters. Making the 900,000 took 67 s, and 69 s with Go cleaning up more often.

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

## Moving chunks

In one container on the Mac, 3 chunk servers of which one is new, `balance_mbps = 500`, and each flush of a disk made 5 ms longer, as a consumer SSD may take. One run each, except for the last row, with 2:

| Chunks of | A flush for each chunk | One for up to 256 |
| --- | --- | --- |
| 16 KB, 30,000 files | 551 a second, 8.8 MB/s | **5,299 a second, 84.8 MB/s** |
| 1 MB, 1,200 files | 188 and 190 MB/s | 95 and 286 MB/s |

The time has up to 3 s in it until a round begins, and with 95 MB/s it took two rounds. On the three servers, with a flush for each, a balancing took 16 minutes at some 21 MB/s, at times 5 MB/s.
