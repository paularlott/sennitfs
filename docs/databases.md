# Databases and virtual machines

Both work on a [mount](mount.md) and are safe there: what was synced is on the write copies of the bucket, each on another machine. `test/db.sh` and `test/journal.sh` kill MariaDB, SQLite and the mount while they write, and nothing that was said to be saved was lost.

**Nothing has to be set.** A bucket with the default chunks of 1 MiB is as fast as one with 64 KiB, on three servers with SATA SSDs and 2.5 Gbit/s:

| | Unit | Better | 1 MiB chunks | 64 KiB chunks |
| --- | --- | --- | --- | --- |
| Virtual disk, 4 KB, one at a time | reads + writes a second | higher | **2,702 + 1,156** | 2,640 + 1,128 |
| The same, 16 at once | reads + writes a second | higher | 5,937 + 2,525 | **6,096 + 2,596** |

In the middle of 3 and 8 runs. Of what is read and written here and there, 70% were reads, with a sync after every 32 writes.

A large file written from start to end is half as fast with 64 KiB (120 MB/s instead of 245 on a test server), and masters have 16 times as many chunks to keep. So choose small chunks (`sennit bucket create --chunk-size 64KiB NAME`) only if you tried it with your own load and it was faster. It can't be changed later. A bucket of their own is still a good idea, for [snapshots](snapshots.md) and quotas.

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

A disk image is a file on the mount, `raw` or `qcow2`. Linux guests in qemu with KVM and virtio disks were tried with both ([what was tested](testing.md#virtual-machines)):

```bash
qemu-system-x86_64 -enable-kvm ... \
  -drive file=/mnt/vm1.img,format=raw,if=virtio,cache=none,aio=native,discard=unmap
```

- **`cache=none`**, with `aio=native`, `threads` or `io_uring`. The kernel of the host then doesn't keep the same data a second time. `cache=writeback` with `aio=threads` is safe too.
- **`raw` and `qcow2` were about as fast.** Make qcow2 with `preallocation=metadata`, as was done here.
- **`discard=unmap`** gives room back that the guest frees, when it runs `fstrim` or mounts with `discard`. The room on the disks follows once the chunks are deleted, see `unused_time` and `delete_wait`.
- **An image can't be opened twice by mistake.** qemu locks it, and that counts on all machines. After a machine or its mount died, another can open the image when that lock is gone, which takes up to `session_time`, 60 s unless set. If only qemu died it can be opened at once.
- **When a master or chunk server fails** the guest waits and sees no error: 3 to 5 s for the active master, mostly 0.1 to 0.3 s for a chunk server, once 2.3 s.
- **Snapshots:** those of the [bucket](snapshots.md) take all images in it at one moment, as after a power cut. Guests started from one were sound. Stop the machine, or have its guest agent freeze the file systems, for a clean one.
- **A template:** `sennit clone template.img vm2.img` takes about 0.1 s whatever the size, and both can be written to from then on. Stop the machine first, or it is as after a power cut.
- **Live migration** needs no copy of the disk: both hosts have the mount. With `cache=none` it worked, and the guest stood still for 28 to 55 ms.

[Quotas](buckets.md#quota) count an image as large as it is, also where nothing was written to it yet.
