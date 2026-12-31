# Databases and virtual machines

Both work on a [mount](mount.md) and are safe there: what was synced is on the write copies of the bucket, each on another machine. `test/db.sh` and `test/journal.sh` kill MariaDB, SQLite and the mount while they write, and nothing that was said to be saved was lost.

**Give virtual disks and large databases a bucket with chunks of 64 KiB.** It isn't faster, but it wears the disks less:

```bash
sennit bucket create --chunk-size 64KiB vms
```

| | Unit | Better | 1 MiB chunks | 64 KiB chunks |
| --- | --- | --- | --- | --- |
| **Written to the disks for each change of 4 KB**, all copies together | | | | |
| Changes spread evenly over 1 GB | KB | lower | 146.6 | **8.3** |
| Mostly in the same places | KB | lower | 21.2 | **12.9** |
| SQLite in WAL mode, for each insert | KB | lower | 26.1 | 26.0 |
| **Speed as a virtual disk** | | | | |
| 4 KB, one at a time | reads + writes a second | higher | **2,702 + 1,156** | 2,640 + 1,128 |
| The same, 16 at once | reads + writes a second | higher | 5,937 + 2,525 | **6,096 + 2,596** |
| One large file written | MB/s | higher | **245** | 120 |

- **Why:** a small change is stored by itself. Once 8 or more have come together in one chunk's piece of the file and it is left alone for some seconds, that whole piece is written again. With 1 MiB that is 16 times as much. A small database whose file fits in a few chunks gains nothing by it.
- **With 64 KiB** some of that is only put off: in this minute few pieces had 8 changes. Over a long time it is more than 8.3 KB.
- **Rewriting less with 1 MiB was tried** and isn't done: waiting for 32 changes, not 8, wrote as little as 64 KiB chunks here, but the file was then read 19% slower from start to end, and 21% slower in 4 KB pieces, 16 at once.
- **The price** is half the speed for large files written from start to end, and 16 times as many chunks for the masters to keep. So leave the default for everything else. It can't be changed later.

`test/churn.sh`, one run each: 18,000 changes in a minute, two copies, clearing up included. The speed of virtual disks is from three servers with SATA SSDs, the middle of 3 and 8 runs, 70% reads and a sync after every 32 writes. That of the large file is from one test server.

## SQLite

```sql
PRAGMA journal_mode = WAL;
```

- **WAL is 8 to 10 times as fast** as the default journal. That makes a file, syncs it and removes it for each change, and each of these steps goes to the masters.
- **WAL is for one machine at a time.** SQLite needs shared memory for it, which two machines don't have. For a database that several machines write to, stay with the default journal: locks count between mounts.
- `PRAGMA locking_mode = EXCLUSIVE` is faster still, when only one program uses the database.
- Many changes in one transaction cost about as much as one.

## MariaDB, MySQL and others

- Nothing has to be set. Give the database enough memory of its own (`innodb_buffer_pool_size`), so that less is read from the cluster.
- **One server for one folder.** After its machine died, another can open the files once the locks of the first are gone, which takes `session_time`, 60 s unless set. MariaDB gives up after 30 s, so have it started again (`Restart=always` in systemd).

## Virtual machines

A disk image is a file on the mount, `raw` or `qcow2`.

- **`cache=none`**, with `io=native` or `io=threads`. The kernel of the host then doesn't keep the same data a second time, and many reads and writes are under way at once.
- **`raw` is less work**, as qcow2 has tables of its own to read and write. Make qcow2 with `preallocation=metadata`, and `cluster_size=64k`, its default, which suits chunks of 64 KiB.
- **Snapshots:** those of the [bucket](snapshots.md) take all images in it at one moment, as after a power cut. Stop the machine, or have its guest agent freeze the file systems, for a clean one.
- **Moving a machine to another host** needs no copy: both have the mount. The image must never be open on two hosts at once, but for a live migration, which sees to that itself. That wasn't tried yet.
- Real virtual machines weren't tested yet, only the same kind of load on a file.

[Quotas](buckets.md#quota) count an image as large as it is, also where nothing was written to it yet.
