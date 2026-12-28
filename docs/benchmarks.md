# Benchmarks

All on one Mac (18 cores, NVMe) in December 2026, with Linux in a container (OrbStack) and **every server and the client on this one machine**. So there is no real network between them, and the disk is faster than the SATA SSDs this is meant for. Other work was going on, and the same run can differ by 40%. **Take the figures as what the software can do, not as what the four servers will.**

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
- **CephFS takes about 3 minutes for the first of these**, by Paul's account, on other hardware and over a real network. So this comparison is only an indication until it is run on the same servers.
- One rsync makes some 18 calls for each file, one after another, and that is what limits it. The masters and disks have room to spare, so **several at once are faster**.
- A mount remembers up to 2 million names and files (`--remember`), which takes up to about 2.6 GB of memory. With fewer than the tree has, rsync is slower: 134 s instead of 82 s for the 400,000 with a limit of 500,000, measured one after the other.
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
