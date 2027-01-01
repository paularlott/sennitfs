# Databases and virtual machines

Both work on a [mount](mount.md) and are safe there: synced data is on the bucket's write copies, each on a different machine. `test/db.sh` and `test/journal.sh` kill MariaDB, SQLite and the mount while they write, and nothing that was reported as saved was lost. In its default mode, SQLite marks a change as saved by removing its journal file. So removing a file that was synced waits for the masters, while other removals reach them a moment later.

**Give virtual disks and large databases a bucket with chunks of 64 KiB.** This isn't faster, but it wears the disks less:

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
| 4 KB, 16 at once | reads + writes a second | higher | 5,937 + 2,525 | **6,096 + 2,596** |
| One large file written | MB/s | higher | **245** | 120 |

- **Why:** a small change is first stored separately. Once one chunk's piece of the file has 8 or more changes and hasn't been written to for some seconds, that whole piece is written again. With 1 MiB chunks that is 16 times as much data. A small database whose file fits in a few chunks gains nothing from smaller chunks.
- **With 64 KiB chunks** some of that writing is only postponed: in the minute of this test, few pieces had 8 changes. Over a long time it is more than 8.3 KB.
- **Rewriting less often with 1 MiB chunks was tried**, but SennitFS doesn't do it. Waiting for 32 changes instead of 8 wrote as little as 64 KiB chunks in this test, but the file was then read 19% slower from start to end, and 21% slower in 4 KB pieces, 16 at once.
- **The price** is half the speed for large files written from start to end, and 16 times as many chunks for the masters to keep track of. So use the default for everything else. You can't change the chunk size of a bucket later.

The amounts written are from `test/churn.sh`, one run each: 18,000 changes in a minute, two copies, including cleaning up. The speed of virtual disks was measured on three servers with SATA SSDs: the median of 3 to 8 runs, with 70% reads and a sync after every 32 writes. The speed of the large file is from one test server.

## SQLite

```sql
PRAGMA journal_mode = WAL;
```

- **WAL is 8 to 10 times as fast** as the default journal. The default journal creates a file, syncs it and removes it for each change, and each of these steps goes to the masters.
- **Use WAL from one machine at a time.** SQLite needs shared memory for it, which two machines don't have. For a database that several machines write to, keep the default journal: locks work across mounts.
- `PRAGMA locking_mode = EXCLUSIVE` is faster still, when only one program uses the database.
- Many changes in one transaction cost about as much as one.

## MariaDB, MySQL and others

- You don't have to configure anything. Give the database enough memory of its own (`innodb_buffer_pool_size`), so that it reads less from the cluster.
- **Run only one database server on a folder.** If its machine dies, another server can open the files once the locks of the first are released, which takes `session_time`, 60 s by default. MariaDB gives up after 30 s, so have it restarted automatically (`Restart=always` in systemd).

## Virtual machines

A disk image is a file on the mount, `raw` or `qcow2`. Linux guests in qemu with KVM and virtio disks were tried with both ([what was tested](testing.md#virtual-machines)):

```bash
qemu-system-x86_64 -enable-kvm ... \
  -drive file=/mnt/vm1.img,format=raw,if=virtio,cache=none,aio=native,discard=unmap
```

- **`cache=none`**, with `aio=native`, `threads` or `io_uring`. The host's kernel then doesn't cache the same data a second time. `cache=writeback` with `aio=threads` is safe too.
- **`raw` and `qcow2` were about as fast.** Create qcow2 images with `preallocation=metadata`, as in this test, and leave `cluster_size` at 64k, which suits chunks of 64 KiB.
- **`discard=unmap`** returns the space that the guest frees, when the guest runs `fstrim` or mounts with `discard`. The space on the disks is free once the chunks are deleted, see `unused_time` and `delete_wait`.
- **An image can't be opened twice by mistake.** qemu locks it, and the lock works across all machines. If a machine or its mount dies, another machine can open the image when that lock is released, which takes up to `session_time`, 60 s by default. If only qemu died, the image can be opened immediately.
- **When a master or chunk server fails** the guest waits and sees no error. This took 3 to 5 s for the active master, and mostly 0.1 to 0.3 s for a chunk server, once 2.3 s.
- **Snapshots:** a [snapshot of the bucket](snapshots.md) captures all images in it at the same moment, in the state they would have after a power cut. Guests started from such a snapshot were intact. For a clean snapshot, stop the virtual machine, or have its guest agent freeze the file systems.
- **A template:** `sennit clone template.img vm2.img` takes about 0.1 s whatever the size, and you can write to both images from then on. Stop the virtual machine first, or the copy is in the state it would have after a power cut.
- **Live migration** doesn't copy the disk, as both hosts have the mount. It worked with `cache=none`, and the guest paused for 28 to 55 ms.

[Quotas](buckets.md#quota) count the full size of an image, including the parts that haven't been written to yet.
