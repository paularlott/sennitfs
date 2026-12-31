# Databases and virtual machines

Both work on a [mount](mount.md) and are safe there: what was synced is on the write copies of the bucket, each on another machine. `test/db.sh` and `test/journal.sh` kill MariaDB, SQLite and the mount while they write, and nothing that was said to be saved was lost.

**Use a bucket of their own** with small chunks:

```bash
sennit bucket create --chunk-size 64KiB databases
```

| On one test server | Unit | Better | 1 MiB chunks | 64 KiB chunks |
| --- | --- | --- | --- | --- |
| Disk of a virtual machine, 4 KB, one at a time | reads + writes a second | higher | 295 + 129 | **851 + 379** |
| The same, 16 at once | reads + writes a second | higher | 3,723 + 1,582 | **4,120 + 1,748** |
| One large file written | MB/s | higher | **245** | 120 |

A cluster in one container, with 0.2 ms added to each packet. Of what is read and written here and there, 70% were reads, with a sync after every 32 writes.

So small chunks are for files that are read and written in places. For a large file that is written from start to end, such as an image to keep, leave the default. It can't be changed later.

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
