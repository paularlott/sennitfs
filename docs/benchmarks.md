# Chunk store benchmarks

Chunks can be kept in two ways: in **Badger's value log** (the default), or as **plain files** with a small Badger index. `cmd/chunkbench` compares them:

```
go run ./cmd/chunkbench -dir /path/on/the/disk    # uses up to about 5 GB, removes it after
```

## In short

- **Files do clearly better with `chunk_sync` off, which is the default.** With 8 writers they store 1 MiB chunks about 3 to 10 times as fast, deleting gives the space back at once, and nothing has to be cleaned up later.
- **Badger is better for very small chunks** (about 3 times on Linux for 4 KiB).
- With sync on, and when reading, neither wins clearly on Linux.
- On the SATA SSDs this is meant for (about 500 MB/s) and a LAN, both are probably faster than the disk or the network. **The way they fail matters more than the speed**, and there files are better as well.

Badger stays the default, as Paul asked. Going by these results, I'd use files.

## Results

MB/s. The two numbers are two runs. Linux is the one that counts: it is what Sennit will run on.

**Storing, sync off** (8 writers unless it says 1)

| Chunk | Linux Badger | Linux files | macOS Badger | macOS files |
| --- | --- | --- | --- | --- |
| 256 KiB | 1076, 1411 | 3475, 3827 | 2134, 1869 | 1071, 1985 |
| 1 MiB, 1 writer | 798, 997 | 2134, 2285 | 1340, 1409 | 1629, 1796 |
| 1 MiB | 779, 1543 | 6970, 8118 | 1717, 2596 | 7580, 8497 |
| 4 MiB | 1803, 1601 | 12469, 11293 | 1800, 2623 | 14580, 11558 |

These are speeds into memory. Counting until all of it is on the disk, 1 MiB with 8 writers on Linux is 745 and 1492 for Badger, 2592 and 4233 for files. Badger writes with one goroutine, so more writers help it little.

**Storing, sync on, Linux** (four runs, as they differ so much)

| Chunk | Writers | Badger | Files |
| --- | --- | --- | --- |
| 256 KiB | 1 | 68, 140, 206, 205 | 90, 115, 158, 73 |
| 256 KiB | 8 | 30, 208, 293, 262 | 73, 292, 129, 281 |
| 1 MiB | 1 | 281, 312, 360, 346 | 87, 244, 318, 196 |
| 1 MiB | 8 | 444, 436, 466, 583 | 413, 752, 617, 627 |
| 4 MiB | 1 | 476, 690, 682, 466 | 629, 583, 537, 492 |
| 4 MiB | 8 | 573, 991, 1057, 1220 | 584, 979, 1372, 1394 |

**Don't compare sync on macOS.** Badger shows 1315 and 1647 there and files 93 and 76, because they don't do the same: files wait until the drive has written its cache (`F_FULLFSYNC`), and Badger (`msync`) doesn't.

**Reading 1 MiB chunks at random, Linux**, hash checked

| Readers | Badger, first time | Files, first time | Badger, again | Files, again |
| --- | --- | --- | --- | --- |
| 1 | 1274, 1261 | 1142, 1271 | 1858, 1861 | 2756, 2720 |
| 8 | 7483, 8239 | 11227, 11145 | 12766, 13335 | 15324, 16514 |

**100,000 chunks of 4 KiB, Linux**

| | Badger | Files |
| --- | --- | --- |
| Stored per second, 8 writers | 88,000, 102,000 | 29,000, 36,000 |
| Opening, ms | 107, 141 | 85, 75 |
| Listing all, ms | 12, 9 | 10, 9 |
| On disk for 390 MiB | 409 MiB | 398 MiB |

Listing never touches the content, in either.

**Deleting half of 3 GiB at random, Linux, sync off**

| | Badger | Files |
| --- | --- | --- |
| On disk before | 3072 MiB | 3072 MiB |
| After deleting | 3072 MiB | 1536 MiB |
| After Reclaim | what is live, within 1 MiB | the same, nothing to do |
| Reclaim takes | 2.3 s, 2.4 s (sync on: 6.9 s, 6.2 s) | 0 |
| Reads meanwhile | 12% and 17% slower | |
| Slowest 1% of stores meanwhile | 18 ms and 34 ms, instead of 7 ms and 6 ms | |

Reclaim gave everything back here because every value log file was half garbage. A file with less than 30% garbage is left alone, so in general up to 30% of Badger's space can be garbage, and to free 1 GB it may write up to 2.3 GB. That is wear that files don't have.

## How failures differ

| | Badger | Files |
| --- | --- | --- |
| Disk really full | The **process is killed**: it writes through memory maps. Sennit stops at `MinFree`, but another program can still fill the disk | An error for the content. The small index has the same problem |
| Unreadable sector | Also a signal. Sennit catches it, but then Reclaim refuses until a restart | An error, for one chunk |
| One bad byte | By itself Badger drops the rest of that 256 MB file when it opens or collects garbage. Sennit repairs the checksum first, so only the one chunk is lost | One chunk |
| Process killed at a bad moment | By itself Badger 4.9.6 can then refuse to open: it finds an empty file it was making. Sennit removes those first | Same for the index, same cure |
| Files open for 1 TB | About 4,000, always. Raise the limit (`LimitNOFILE`) | None |

The code that works around these depends on Badger's file format, so it has to be checked with each new version of Badger.

## Caveats

- This was a Mac with a fast NVMe drive, and Linux in OrbStack on the same Mac, in the container's own filesystem. **Not the consumer SATA SSDs it is meant for**, which are some ten times slower and far slower at fsync. Run it on one before deciding.
- The tests write 0.25 to 3 GB. A cheap SSD slows down once its fast cache is full, which this doesn't show.
- "First time" isn't truly cold. On Linux the kernel was asked to drop the files, but macOS below it may still have them. On macOS nothing was dropped, so those numbers are left out.
- Other work was going on on the machine. With sync off and reading, the runs mostly agree within 30%, with exceptions up to 2 times (Badger, 1 MiB, 8 writers). With sync on they differ up to 10 times, so small differences there mean nothing.
- At most 8 CPU cores were used.
