# Tags and archiving

Tags describe what kind of disk something is and where it is. A bucket's rule uses tags to say which disks its copies go on. So one cluster can have both fast and cheap storage, and keep copies in different racks or buildings. [Where data is placed](placement.md) explains how disks are chosen, with examples.

## On which disks: tags

A tag is any word you like, without spaces. SennitFS doesn't know what it means: it doesn't detect an `ssd` automatically, and `rack=1` is only a word with a `=` in it. Use the same words everywhere.

| Tag | Give it to | Says |
| --- | --- | --- |
| `ssd`, `hdd`, `nvme` | a disk | what kind of disk it is |
| `dc=mel`, `site=home` | a server | which building it is in |
| `rack=a`, `room=2`, `power=ups1` | a server | what fails together |

```bash
sennit server list                                # names, folders and existing tags
sennit server tag node1 dc=mel rack=a             # the server, so all its disks, including ones added later
sennit server tag node1 /mnt/ssd1 ssd             # only this disk: give its folder as in the configuration
sennit server tag node1 /mnt/hdd1 hdd
sennit server untag node1 rack=a
```

The masters store the tags, so you don't have to restart anything. The web UI shows and sets them on its Servers page. A script that sets up machines can run these commands every time, as adding an existing tag changes nothing.

A bucket's copies can then ask for tags:

| `--copies` | Means |
| --- | --- |
| `3` | 3 copies on any disks |
| `"3 ssd"` | on disks with the tag `ssd` |
| `"2 dc=mel+ssd"` | `+` means and: disks with both tags |
| `"3 dc=mel/dc=syd"` | `/` means or: in either place |
| `"2 dc=mel, 1 dc=syd"` | a comma starts another group: 2 copies here and 1 there |
| `"1 rack=a+ssd, 1 rack=b+ssd"` | all of these together: an SSD in each of two racks |

```bash
sennit bucket create --copies "2 dc=mel, 1 dc=syd" media
sennit bucket set media --copies "3 ssd"        # existing data moves
```

- **Copies are always on different servers** if enough servers match. Only if there are fewer matching servers than copies do the remaining copies go on other disks of the same server. `status` counts those chunks as "on one server", and the copies are separated once another server matches. A server that is only down is no reason to put copies together.
- **A rule never stops a write.** If there is no space where a copy belongs, the copy goes to another server. `status` counts it as "to be moved", and it moves later.
- **A rule can't use a tag that no disk has.** The command refuses it and lists the existing tags.
- **A rule says where copies belong, but doesn't guarantee it.** So "only SSD" holds as long as the SSDs have space. `sennit status` shows what is stored elsewhere.

## Four kinds of bucket with SSDs and hard drives

This example has three machines with an SSD each, and two of them also have a hard drive:

```bash
sennit server tag node1 /mnt/ssd1 ssd
sennit server tag node2 /mnt/ssd1 ssd
sennit server tag node3 /mnt/ssd1 ssd
sennit server tag node1 /mnt/hdd1 hdd
sennit server tag node2 /mnt/hdd1 hdd
```

| For | Created with |
| --- | --- |
| Databases, websites: only SSD | `sennit bucket create --copies "2 ssd" fast` |
| Backups, media: only hard drives | `sennit bucket create --copies "2 hdd" big` |
| Anything: any disk | `sennit bucket create --copies 2 any` |
| New files on SSD, later on hard drives | `sennit bucket create --copies "2 ssd" --archive-copies "2 hdd" --archive-after 12h tiered` |

- **Two copies on hard drives need hard drives in two machines**, and three copies need them in three. Otherwise both copies are on one machine, and `status` says so.
- **A bucket without tags uses all disks, and over time mostly the emptiest**, which are often the large hard drives. In a test with SSDs 7% full and new hard drives, all of a bucket was on the hard drives after some minutes. So before you add the first hard drive, tag the SSDs and set `--copies "2 ssd"` on the buckets that should stay there: `sennit bucket set NAME --copies "2 ssd"`.
- **Writing large files to hard drives** isn't slow. Reading many small files is, as a hard drive can only find about 100 places a second.

**To add a hard drive,** see [how to](change-disks-and-servers.md#add-a-disk).

## Racks, rooms and sites

Copies are always on different machines, but SennitFS doesn't know which machines fail together. Tag the machines, and name the places in the rule, with one group for each:

```bash
sennit server tag node1 dc=mel rack=a
sennit server tag node2 dc=mel rack=b
sennit server tag node3 dc=mel rack=c
sennit server tag node4 dc=syd rack=a

sennit bucket create --copies "1 dc=mel+rack=a, 1 dc=mel+rack=b" two-racks
sennit bucket create --copies "1 rack=a, 1 rack=b/rack=c" three-racks    # a, and one of the other two
sennit bucket create --copies "2 dc=mel, 1 dc=syd" two-sites
```

- **You can't ask for "each copy in another rack"** without naming the racks: `--copies "2 rack=a/rack=b"` may put both copies in the same rack.
- **A write waits for the first copies of the rule**, as many as [`--write-copies`](buckets.md) says, 2 by default. With `"2 dc=mel, 1 dc=syd"` those are the two in Melbourne, and the copy in Sydney is made right after. So put the nearest place first. With `"1 dc=mel, 1 dc=syd"` every write waits for the other city.
- **Until that last copy is made**, newly written data is in one place only. To have it in both places before a write is acknowledged, use `--write-copies 3`.
- **Masters have no tags.** Put them in different racks yourself. With two sites, put one master in a third place, as a majority of them must be reachable: see [masters](masters.md).
- **Reads use any copy**, including a distant one.

## Archiving: SSD to HDD

```bash
sennit bucket set media --copies "2 ssd" --archive-copies "3 hdd" --archive-after 7d
sennit promote media:2026/trip      # move a file, or everything in a folder, back to SSD
```

New files go to SSD. Data that hasn't been written to for 7 days moves to HDD. You can also use times such as `12h` and `30d`. SennitFS checks for data to archive every 10 minutes (`scan_every` in `[master]`) and moves it at up to 50 MB/s (`balance_mbps`), so a time such as `10m` can take a little longer. `sennit status` shows how many chunks are archived. The space they used on SSD is free about 10 minutes after they move. `--archive-copies none` turns archiving off, and without a rule nothing is archived.

- **Only writing counts, not reading.** So a backup or a search changes nothing, and you can predict where a file will be. Renaming, `chmod`, `chown` and `sennit clone` don't count either: a clone is as old as its original.
- **Two things bring content back:** writing it again, and `sennit promote`. Both restart the time.
- **`promote` returns immediately**, and the chunks move in the background. You can read and write the files the whole time, wherever they are. Anyone who may write in the bucket may promote.
- **Archiving works on chunks, not whole files.** If you write to part of a large file, only that part comes back.
- **Don't use an archive rule on a bucket whose files are read a lot but seldom written**, such as the code of a website. Otherwise they are read from HDD after that time.
- **Files in one bucket that share a chunk** also share its time: the latest write counts.
- **Each bucket follows its own rule and time**, so a chunk used by two buckets can be on SSD for one and on HDD for the other. Copies are on different machines, so with few machines each bucket gets only part of what it asks for.
