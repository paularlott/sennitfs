# Benchmarks

All on one Mac (18 cores, NVMe) in December 2026, with Linux in a container (OrbStack) and **every server and the client on this one machine**. So there is no real network between them, and the disk is faster than the SATA SSDs this is meant for. Other work was going on, and the same run can differ by 40%. **Take the figures as what the software can do, not as what the four servers will.**

## Many small files

`test/tree.sh` copies a folder in with 8 `cp` at once, drops the kernel's caches, and then runs `rsync -a` from there to another folder on the same storage. Content, names, owner, mode and time are compared at the end.

@@TREE@@

- **CephFS takes about 3 minutes for the first of these**, by Paul's account, on other hardware and over a real network. So this comparison is only an indication until it is run on the same servers.
- One rsync makes some 18 calls for each file, one after another, and that is what limits it. The masters and disks have room to spare, so **several at once are faster**.
- A mount remembers up to 2 million names and files (`-remember`), which takes up to about @@RSS@@. With fewer than the tree has, rsync is slower: 134 s instead of 82 s for the 400,000 with a limit of 500,000.
- Over a 2.5 Gbps network, all that is written goes out twice, for two copies. For the 3.5 GiB of the first tree that alone is about 25 s.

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

**Metadata**, on each master, without a network

| | Pebble, "1s" | Badger as before, flushing before each answer |
| --- | --- | --- |
| New files per second | 19,000 to 20,300 | 10,500 |
| Bytes written per file | 1,200, rising to 2,300 | 6,650 |
| Flushes per 1,000 files | 1 to 2 | 72 |
| Kept on the disk per file | 335 bytes | 1,145 bytes |

@@SCALE@@
