# Production checklist

The defaults suit a home or a small office: they are fast, easy on consumer SSDs, and safe against losing any one machine. This page is about what to change, and what to know, when more depends on your cluster. SennitFS is still [alpha software](../README.md): it hasn't been through months of real use.

## Before you begin

- [ ] **Three masters on three machines.** Masters decide by majority, and masters that share a machine are lost together. Have one or three, not two: see [masters](masters.md). `sennit status` says `SAME MACHINE?` when it finds several at one address. It can't see that two virtual machines are on one host.
- [ ] **Chunk servers on at least as many machines as copies**, preferably one more. Then lost copies can be repaired immediately.
- [ ] **All machines losing power at the same time:** [choose below](#when-the-power-goes-everywhere) how to protect against this.
- [ ] **[A key for each part](keys.md)**, and the cluster key only on masters. Keep a copy of the cluster key somewhere safe outside the cluster.
- [ ] **HTTPS** for S3: see [below](#on-the-network).
- [ ] **Disks that may be stolen or sent back:** SennitFS doesn't encrypt what it stores. [Encrypt the disks](disk-encryption.md) before you put data on them.
- [ ] **[Alerts](monitoring.md)**, and something outside the cluster that watches it. Test the alerts with `sennit alert test --all`.
- [ ] **A backup of the files elsewhere**, and [backups of the metadata](#backups) from cron.
- [ ] **Practise:** stop a machine, pull a disk, and restore a file from the backup, before you need to.

## When the power goes everywhere

A write is acknowledged when it is on several machines, and each of them flushes to its disk **once a second**. So losing one machine loses nothing. When **all or most machines lose power at the same moment**, up to about the last second of changes can be lost, including data that a program had synced:

- **A database that was being written to may be damaged**, not just a second out of date, because its files don't all go back to the same moment. Check the database, and keep dumps of it elsewhere.
- **A file that was created or replaced in that second may be unreadable.** `sennit repair damaged` lists such files.
- Files that weren't being changed are unaffected.

Either of these closes that gap:

- **A UPS that shuts the machines down properly.** A normal stop flushes everything. This doesn't cost any speed.
- **`flush_every = "0s"`**, in `[master]` and `[chunks]` on every machine. Each write is then on the disks before it is acknowledged. With this setting nothing that was synced was lost in [six power cuts](testing.md#failures-on-real-servers) that hit all machines at once. It is much slower on consumer SSDs and wears them more ([figures](benchmarks.md)). It is meant for SSDs with power-loss protection, which flush quickly.

```toml
[master]
flush_every = "0s"

[chunks]
disks = ["/mnt/ssd1"]
flush_every = "0s"
```

No setting can detect a disk that reports a flush it hasn't done.

## Copies

- **Use `--copies 3`** for important data. With 2, losing one machine leaves a single copy until the lost copies are repaired.
- **`--write-copies`** is how many copies must be stored before a write is acknowledged, 2 by default. The others follow within moments. If a file must not depend on two machines even for that long, set this as high as `--copies`. Writes then wait for the slowest machine, and fail if fewer machines than that are available.
- **`sennit mount --sync`** saves each new file before `close` returns. Without it, a file closed in the last moment (up to about 0.3 s) can be missing if the machine with the mount dies. A program that calls `fsync` doesn't need this.

## On the network

- **Traffic between the parts of SennitFS** is always encrypted, and both sides prove who they are.
- **S3 uses plain HTTP by default.** The content of files then crosses the network unencrypted. `tls = true` in `[s3]` [turns on HTTPS](s3.md#https). The web UI uses [HTTPS](web-ui.md#https) by default.
- **S3 clients can leave out the checksum of what they send** ("unsigned payload"), and many do over HTTPS. Over plain HTTP that means nobody notices if the data is changed on the way, which is another reason to use HTTPS.
- **NFS isn't encrypted, and trusts its clients** about who their users are. In `allow`, list only addresses you trust. Set `root_squash = true` unless root on the clients should also be root here, and limit the server's [key](keys.md) to the buckets it serves. Where that isn't enough, use a [mount](mount.md), which is encrypted and has a key.
- **Revoked rights** stop working immediately on the masters. S3 and NFS servers and the web UI can keep using what they knew for some seconds, and the web UI keeps showing pages for as long as no master answers. Nothing can be changed during that time.
- **Keep SennitFS's own ports**, 7700 and 7701 in the examples, off the internet.

## The clock of the machine

`cat /sys/devices/system/clocksource/clocksource0/current_clocksource` should say `tsc`. Some small computers say `hpet`, because the kernel found the processor's own clock to be wrong at startup. Reading the time then takes over 20 times as long: 1.3 to 1.8 µs instead of 0.06. On such a computer, a mount spent a fifth of its processor time on reading the clock while it stored small files. Everything works, but with more load. A newer BIOS may help.

## Backups

Copies and snapshots aren't backups: they are lost with the cluster. [Send](send.md) the files to another cluster, or copy them elsewhere with rsync or rclone.

If the disks of **all** masters are lost, only a backup of the metadata says which content belongs to which file. **SennitFS doesn't create this backup automatically.** Run this from cron, on a machine with a master:

```bash
sennit master backup /backup/sennit.copy --keep 7 --chunk-servers
```

Set `unused_time` in `[master]` to more than the time between two backups, such as `"26h"` for a daily one. Otherwise, content that was deleted after the backup may be gone when you need it. [Backup](backup.md) has the details, and explains how to start again from a backup.

## When a key may have been seen

- **The key of one part:** run `sennit key revoke NAME`, and create another.
- **The cluster key**, or when somebody who had it leaves: [change it](keys.md#another-cluster-key) while the cluster runs.

## What hasn't been tried

- Months of use, pulling the plug (power cuts were [simulated below the file system](testing.md#failures-on-real-servers)), and disks of many terabytes.
- More than 10 million files. Everything is designed for 100 million, but at that scale one check of all chunks may take longer than the 10 minutes between two checks.
- Masters and chunk servers on anything but Linux. The Mac is for clients.

[What was tested](testing.md) has the details.
