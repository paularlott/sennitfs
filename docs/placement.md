# Where data is placed

This page explains which machines and disks SennitFS stores your data on, and why, with examples. To choose the disks yourself, see [tags and archiving](tags-and-archiving.md).

A file is split into chunks, of 1 MiB by default, and each chunk is placed separately. So the chunks of a large file are spread over all suitable disks. A bucket's rule (`--copies`) says how many copies of each chunk there are, and which disks they belong on.

## The rules, most important first

1. **Enough copies.** A write is only acknowledged once as many copies are stored as [`--write-copies`](buckets.md#copies) says, 2 by default.
2. **Each copy on another machine.** Two copies only share a machine if fewer machines match the bucket's rule than it has copies. They are then on different disks. Two copies are never on the same disk.
3. **On the disks that the bucket's rule asks for.** If those have no space or are down, a copy goes to another disk for now, and moves later. So a rule about tags never stops a write.
4. **More on disks with more free space.** Among the disks that are left, each has a chance in proportion to its free space.

A disk gets no new chunks if its server is down, if it is being [drained](servers-and-disks.md), or if it has less than 64 MiB left for chunks.

## How a disk is chosen

For each chunk, SennitFS calculates a score for every disk, from the chunk's checksum and the disk's free space, and the highest scores win. This looks random, but the same chunk gets the same result as long as the free space hardly changes. So nothing needs to store a plan, and mounts and S3 and NFS servers can choose disks without asking a master each time.

- **Without tags**, the servers are chosen first, and then each server chooses one of its own disks. A server's chance follows its disk with the most free space, not the total of its disks. So a server with four disks of 1 TB first gets as many chunks as a server with one such disk. Rebalancing evens that out later.
- **With tags in the rule**, the disks themselves are chosen, each by its own free space.
- **The machine that writes isn't preferred.** A program on `node1` doesn't get its copies on `node1`. For reading, a copy on the same machine is used first. Otherwise any copy is used, even one in another building.
- **Identical chunks are stored once.** If two buckets use the same chunk, its copies must suit both rules.

## Examples

The percentages are rounded, and are for empty disks. A test (`TestPlacementExamples`) checks where the copies go in examples 1 to 8.

### 1. Three equal machines, 2 copies

```bash
sennit bucket create --copies 2 photos
```

Each of `node1`, `node2` and `node3` has one disk of 1 TB.

| The copies of a chunk are on | Share of the chunks |
| --- | --- |
| `node1` and `node2` | 33% |
| `node1` and `node3` | 33% |
| `node2` and `node3` | 33% |

A file of 30 MiB has 30 chunks, and each machine stores about 20 of them. Any one machine can fail, and every chunk still has a copy. The three disks hold about 1.5 TB of files.

### 2. Machines of different sizes, 2 copies

`node1` and `node2` have 4 TB each, and `node3` has 1 TB.

| The copies of a chunk are on | Share of the chunks |
| --- | --- |
| `node1` and `node2` | 71% |
| `node1` and `node3` | 14% |
| `node2` and `node3` | 14% |

The large machines get most of the data. `node3` fills up a little faster for its size, because two copies can't both be on `node1`. Rebalancing corrects that.

**How much fits:** with 2 copies, half of the total space, here 4.5 TB. But if one machine is larger than all others together, only as much fits as the others have: with 8 TB, 1 TB and 1 TB that is 2 TB. With 3 copies on three machines, it is the size of the smallest machine. A little less fits in practice, as SennitFS keeps some space free on each disk.

### 3. SSDs and hard drives

Three machines have an SSD of 1 TB with the tag `ssd`. `node1` and `node2` also have a hard drive of 8 TB with the tag `hdd`.

| `--copies` | Where the 2 copies go |
| --- | --- |
| `"2 ssd"` | The SSDs of two machines, each pair equally often |
| `"2 hdd"` | Always the hard drives of `node1` and `node2` |
| `"1 ssd, 1 hdd"` | One SSD and one hard drive, never in the same machine |
| `2` | Any disks, but mostly the large hard drives |

With `2`, 83% of the chunks are on `node1` and `node2`, and on those machines mostly on the hard drive. So use a tag for buckets that should be fast.

### 4. More copies than matching machines

**A third machine without the tag.** In the cluster of example 3, `"3 hdd"` asks for three hard drives, but there are only two. Two copies go on the hard drives, and the third on the SSD of `node3`. `sennit status` counts these chunks under `to be moved`. The third copy moves once a third machine has a disk with the tag `hdd`.

**More disks with the tag in the same machines.** If `node1` and `node2` have two hard drives each, the third copy of `"3 hdd"` goes on the second hard drive of one of them, and not on `node3`. `sennit status` counts these chunks under `on one server`. All copies are on hard drives, but on two machines instead of three.

**A single machine with two disks.** With 2 copies, one goes on each disk. That protects against a broken disk, but not against losing the machine. Once there is a second machine, the copies are separated.

### 5. The right disks are full

The bucket has the rule `"2 ssd"`, in the cluster of example 3.

| Full | New chunks go to |
| --- | --- |
| The SSD of `node1` | The SSDs of `node2` and `node3` |
| The SSDs of `node1` and `node2` | The SSD of `node3`, and the hard drive of `node1` or `node2` |

In the second case, writing continues and both copies are on different machines. `sennit status` counts these chunks under `to be moved`. The copies on the hard drives move to an SSD once there is space.

### 6. Racks

`node1` and `node2` are in rack `a`, `node3` and `node4` are in rack `b`, and all have equal disks.

```bash
sennit server tag node1 rack=a
sennit server tag node2 rack=a
sennit server tag node3 rack=b
sennit server tag node4 rack=b
```

| `--copies` | Where the 2 copies go | If a rack fails |
| --- | --- | --- |
| `2` | Any two machines. For a third of the chunks, both are in the same rack | Some data can't be read |
| `"2 rack=a/rack=b"` | The same as `2`: the rule only says that either rack is fine | Some data can't be read |
| `"1 rack=a, 1 rack=b"` | One machine in each rack | All data can still be read |

If rack `b` is down, the third rule still allows writes: both copies go to `node1` and `node2`. When rack `b` is back, one of them moves there.

### 7. Two sites

`mel1`, `mel2` and `mel3` have the tag `dc=mel`. `syd1` and `syd2` have the tag `dc=syd`.

```bash
sennit bucket create --copies "2 dc=mel, 1 dc=syd" media
```

1. The program's write goes to two machines in Melbourne. Then it is acknowledged, as `--write-copies` is 2 and the rule names Melbourne first.
2. Right after that, a machine in Sydney fetches the third copy.

Until step 2 is done, the new data is only in Melbourne. To wait for Sydney as well, use `--write-copies 3`: every write then takes at least as long as a round trip between the cities.

### 8. A machine fails

| Cluster | While one machine is down | After 5 minutes |
| --- | --- | --- |
| 3 machines, 2 copies | New chunks go to the other two. Everything can be read | Chunks that had a copy on it are copied to the other two |
| 3 machines, 3 copies | Writes need 2 copies, so they continue | Nothing to copy to: the third copies are created when the machine is back |
| 2 machines, 2 copies | Everything can be read, but **writes fail**, as they need 2 machines | The same |

- **The 5 minutes** are `down_wait` in `[master]`. Most machines are back before that, for example after a restart, and then nothing needs to be copied except what was written meanwhile.
- **Copies aren't put together on one machine** because another is down. That is why the third copy in the second line waits.
- **For writes with only one of two machines,** set `--write-copies 1`. One dead disk can then lose a file that was just saved.

## When chunks move

Chunks don't stay where they were first placed. The masters move them in the background:

| Reason | What moves | Speed |
| --- | --- | --- |
| A disk is more than 5 points fuller or emptier than the average, for example a new one | Chunks, until all disks are about equally full for their size | `balance_mbps`, 50 MB/s |
| You changed a rule or a tag, or there is space at the right place again | Only the copies that are in the wrong place | `balance_mbps` |
| Data is old enough for the [archive rule](tags-and-archiving.md#archiving-ssd-to-hdd) | The copies of those chunks, to the archive disks | `balance_mbps` |
| You drain a disk or server | All of its chunks | `repair_mbps` |
| A server or disk is missing for more than 5 minutes | Nothing moves: its chunks are copied again from their other copies | `repair_mbps` |

**An example:** the rule of a bucket with 60 chunks changes from `"2 ssd"` to `"2 hdd"`.

```bash
sennit bucket set fast --copies "2 hdd"
```

All 120 copies move from the SSDs to the hard drives. In a test this took a few seconds. The files can be read and written the whole time: each new copy is stored and checked before the old one is deleted.

- **Disks are only compared with others that the same rule can use.** Full SSDs beside empty hard drives are fine if no rule allows both.
- **The old copies use space for about 10 more minutes** (`delete_wait`).
- **`sennit maintenance on`** pauses rebalancing and repair. Drains, archiving, and moves because of a rule or tag continue: see [maintenance](change-disks-and-servers.md#maintenance-no-data-is-moved-meanwhile).

## See where your data is

```bash
sennit server list     # every disk: its tags, how full it is, and the number of chunks
sennit status          # chunks that aren't where they belong
sennit bucket list     # the rule of each bucket
```

| Line in `sennit status` | Means |
| --- | --- |
| `too few copies` | Chunks that are missing a copy |
| `to be moved` | Chunks with a copy on another disk than the rule asks for |
| `on one server` | Chunks with several copies on one machine, as too few machines match |
| `just written` | New chunks that are still getting their other copies |
| `rebalancing` | How much is left to move until the disks are equally full |

No command shows the machines of a single file.

## What SennitFS doesn't know

- **Which machines fail together.** Without tags for racks or rooms, and a rule that names them, both copies can be in one rack.
- **Virtual machines on one host** look like different machines. Give chunk servers on the same host the same `machine` in [`[chunks]`](configuration.md).
- **Which disks are fast.** Give them tags.
- **Masters are separate.** This page is about the content of files. Metadata is on all masters, and you choose their machines: see [masters](masters.md).

[Design](design.md#chunks-placing-keeping-deleting) describes how this works inside.
