# Tags and archiving

Tags say what a disk is and where it stands, and a bucket's rule says on which of them its copies go. So one cluster can have fast and cheap storage, and keep copies in different racks or buildings.

## On which disks: tags

A tag is any word you like, without spaces. SennitFS doesn't know what it means: `ssd` isn't noticed by itself, and `rack=1` is only a word with a `=` in it. Use the same words everywhere.

| Tag | Give it to | Says |
| --- | --- | --- |
| `ssd`, `hdd`, `nvme` | a disk | what kind it is |
| `dc=mel`, `site=home` | a server | which building |
| `rack=a`, `room=2`, `power=ups1` | a server | what fails together |

```bash
sennit server list                                # names, folders and the tags there are
sennit server tag node1 dc=mel rack=a             # the server, so all its disks, also later ones
sennit server tag node1 /mnt/ssd1 ssd             # only this disk: its folder as in the configuration
sennit server tag node1 /mnt/hdd1 hdd
sennit server untag node1 rack=a
```

Tags are kept by the masters: nothing to restart. The web UI shows and sets them on its page Servers. Who sets up machines with a script can run these commands each time, as a tag that is there already makes no difference.

A bucket's copies can then ask for them:

| `--copies` | Means |
| --- | --- |
| `3` | 3 copies on any disks |
| `"3 ssd"` | on disks with the tag `ssd` |
| `"2 dc=mel+ssd"` | `+` is and: disks with both |
| `"3 dc=mel/dc=syd"` | `/` is or: in either place |
| `"2 dc=mel, 1 dc=syd"` | a comma begins another group: 2 here and 1 there |
| `"1 rack=a+ssd, 1 rack=b+ssd"` | all of it together: an SSD in each of two racks |

```bash
sennit bucket create --copies "2 dc=mel, 1 dc=syd" media
sennit bucket set media --copies "3 ssd"        # what is there moves
```

- **Copies are always on different servers** if enough of them match. Only if fewer do than there are to be copies, others go on more disks of the same server. `status` counts those chunks as "on one server", and they part once another server matches. One that is only down is no reason to put copies together.
- **A rule never stops a write.** With no room where a copy belongs it goes to another server, `status` counts it as "at the wrong place", and it moves later.
- A tag that no disk has is refused in a rule, with a list of those there are.
- **A rule is where copies belong, and not a promise.** So "only SSD" holds as long as the SSDs have room. `sennit status` says what is elsewhere.

## Four kinds of bucket with SSDs and hard drives

Three machines with an SSD each, and two of them with a hard drive too:

```bash
sennit server tag node1 /mnt/ssd1 ssd
sennit server tag node2 /mnt/ssd1 ssd
sennit server tag node3 /mnt/ssd1 ssd
sennit server tag node1 /mnt/hdd1 hdd
sennit server tag node2 /mnt/hdd1 hdd
```

| For | Made with |
| --- | --- |
| Databases, websites: only SSD | `sennit bucket create --copies "2 ssd" fast` |
| Backups, media: only hard drives | `sennit bucket create --copies "2 hdd" big` |
| Anything: any disk | `sennit bucket create --copies 2 any` |
| New on SSD, later on hard drives | `sennit bucket create --copies "2 ssd" --archive-copies "2 hdd" --archive-after 12h tiered` |

- **Two copies on hard drives need hard drives in two machines**, three copies in three. Otherwise both are on one machine, and `status` says so.
- **A bucket without tags uses all disks, and in time mostly the emptiest**, which are often the large hard drives: with SSDs 7% full and new hard drives, all of a test bucket was on the hard drives after some minutes. So before the first hard drive is added, give the SSDs their tag and the buckets that should stay there `--copies "2 ssd"`: `sennit bucket set NAME --copies "2 ssd"`.
- **Writing to hard drives** isn't slow for large files. Reading many small ones is, as a hard drive finds some 100 places a second.

### Adding a hard drive

Make one filesystem on it, and mount it by its UUID. ext4 is what SennitFS was tested on. `-m 0` keeps nothing back for root, which SennitFS can't use, and `-i 65536` makes fewer of the records for files, as it has few large ones. **This erases the disk:**

```bash
mkfs.ext4 -L sennit-hdd -m 0 -i 65536 /dev/sdX
```

```bash
# /etc/fstab, with the UUID that "blkid /dev/sdX" shows
UUID=... /mnt/hdd1 ext4 defaults,noatime,nofail,x-systemd.device-timeout=10s 0 2
```

```bash
mkdir -p /mnt/hdd1 && mount /mnt/hdd1 && chown sennit: /mnt/hdd1   # the user the service runs as
```

Add it to `disks` in `[chunks]`, restart SennitFS on that machine, wait until `sennit status` is well, and give it its tag.

- **`nofail` lets the machine start without the drive.** The chunk server then reports that disk as failed and goes on with the others. It writes nothing into the empty folder, as that belongs to root: do the `chown` only while the drive is mounted.
- **USB drives work**, but a cable that comes loose is a failed disk. After 5 minutes the chunks are copied elsewhere.

## Racks, rooms and sites

Copies are always on different machines, but SennitFS doesn't know which machines fail together. Tag them, and name the places in the rule, one group for each:

```bash
sennit server tag node1 dc=mel rack=a
sennit server tag node2 dc=mel rack=b
sennit server tag node3 dc=mel rack=c
sennit server tag node4 dc=syd rack=a

sennit bucket create --copies "1 dc=mel+rack=a, 1 dc=mel+rack=b" two-racks
sennit bucket create --copies "1 rack=a, 1 rack=b/rack=c" three-racks    # a, and one of the other two
sennit bucket create --copies "2 dc=mel, 1 dc=syd" two-sites
```

- **There is no "each in another rack"** without naming them: `--copies "2 rack=a/rack=b"` may put both in the same.
- **A write waits for the first copies of the rule**, as many as [`--write-copies`](buckets.md) says, 2 by default. With `"2 dc=mel, 1 dc=syd"` those are the two in Melbourne, and the one in Sydney is made right after. So put the near place first. With `"1 dc=mel, 1 dc=syd"` every write waits for the other city.
- **Until that last copy is made**, what was just written is in one place only. To have it in both before a write counts, `--write-copies 3`.
- **Masters have no tags.** Put them in different racks yourself, and with two sites one in a third place, as most of them have to be reachable: see [masters](masters.md).
- **Reading takes any copy**, also a far one.

## Archiving: SSD to HDD

```bash
sennit bucket set media --copies "2 ssd" --archive-copies "3 hdd" --archive-after 7d
sennit promote media:2026/trip      # a file, or all in a folder, back to SSD
```

New files go to SSD. What wasn't written for 7 days moves to HDD. That is looked for every 10 minutes (`scan_every` in `[master]`) and moves at up to 50 MB/s (`balance_mbps`), so a time such as `10m` can take a little longer. `12h` and `30d` are possible as well. `sennit status` shows how many chunks are archived. The room they had is free some 10 minutes after. `--archive-copies none` ends it, and without a rule nothing is archived.

- **Only writing counts, not reading.** So a backup or a search changes nothing, and it can be told beforehand where a file will be. Renaming, `chmod`, `chown` and `sennit clone` don't count either: a clone is as old as what it was made from.
- **Two things bring content back:** writing it again, and `sennit promote`. Both start the time anew.
- **`promote` returns at once**, and the chunks move in the background. Files can be read and written all the time, from wherever they are. Who may write in the bucket may promote.
- **It goes by chunk, not by file.** Of a large file only the parts that are written come back.
- **Leave the rule off a bucket whose files are read a lot but seldom written**, such as the code of a website. Else they are read from HDD after that time.
- Files that share a chunk in one bucket share its time: the latest counts. **Buckets go by their own rule and time**, so a chunk used by two can be on SSD for one and on HDD for the other. Copies are on different machines, so with few of them each bucket gets a part of what it asks for.
