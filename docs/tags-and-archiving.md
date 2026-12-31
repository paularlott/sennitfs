# Tags and archiving

## On which disks: tags

Give servers and disks tags. A tag is any word you like, SennitFS doesn't know what it means. Those of a server count for all its disks:

```bash
sennit server tag node1 dc=mel rack=1
sennit server tag node1 /mnt/ssd1 ssd     # only this disk
sennit server untag node1 rack=1
```

A bucket's copies can then ask for them:

| `--copies` | Means |
| --- | --- |
| `3` | 3 copies on any disks |
| `"3 ssd"` | on disks with the tag `ssd` |
| `"2 dc=mel+ssd"` | `+` is and: disks with both |
| `"3 dc=mel/dc=syd"` | `/` is or: in either place |
| `"2 dc=mel, 1 dc=syd"` | a comma begins another group: 2 here and 1 there |

```bash
sennit bucket create --copies "2 dc=mel, 1 dc=syd" media
sennit bucket set media --copies "3 ssd"        # what is there moves
```

- **Copies are always on different servers** if enough of them match. Only if fewer do than there are to be copies, others go on more disks of the same server. `status` counts those chunks as "on one server", and they part once another server matches. One that is only down is no reason to put copies together.
- **A rule never stops a write.** With no room where a copy belongs it goes to another server, `status` counts it as "at the wrong place", and it moves later.
- A tag that no disk has is refused in a rule, with a list of those there are.
- Tags are kept by the masters: no configuration to change and nothing to restart. The UI shows and sets them, and `sennit server list` shows them, with how full each disk is.

## Archiving: SSD to HDD

```bash
sennit bucket set media --copies "2 ssd" --archive-copies "3 hdd" --archive-after 7d
sennit promote media:2026/trip      # a file, or all in a folder, back to SSD
```

New files go to SSD. What wasn't written for 7 days moves to HDD. `--archive-copies none` ends it, and without a rule nothing is archived.

- **Only writing counts, not reading.** So a backup or a search changes nothing, and it can be told beforehand where a file will be. Renaming, `chmod`, `chown` and `sennit clone` don't count either: a clone is as old as what it was made from.
- **Two things bring content back:** writing it again, and `sennit promote`. Both start the time anew.
- **It goes by chunk, not by file.** Of a large file only the parts that are written come back.
- **Leave the rule off a bucket whose files are read a lot but seldom written**, such as the code of a website. Else they are read from HDD after that time.
- Files that share a chunk in one bucket share its time: the latest counts. **Buckets go by their own rule and time**, so a chunk used by two can be on SSD for one and on HDD for the other. Copies are on different machines, so with few of them each bucket gets a part of what it asks for.
