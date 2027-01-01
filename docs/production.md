# For production

The defaults suit a home or a small office: fast, kind to consumer SSDs, and safe against losing any one machine. This is what to change, and to know, when more depends on it. SennitFS is still a [proof of concept](../README.md): it hasn't been through months of real use.

## Before you begin

- [ ] **Three masters on three machines.** They decide by majority, so masters that share a machine are lost together. One or three, not two: see [masters](masters.md). `sennit status` says `ONE MACHINE?` when it finds several at one address. It can't see that two virtual machines are on one host.
- [ ] **Chunk servers on at least as many machines as copies**, better one more: then lost copies can be made again at once.
- [ ] **All machines losing power at once:** [choose below](#when-the-power-goes-everywhere).
- [ ] **[A key for each part](keys.md)**, and the cluster key only on masters. Keep a copy of that key somewhere safe outside the cluster.
- [ ] **HTTPS** for S3 and the web UI: [below](#on-the-network).
- [ ] **[Alerts](monitoring.md)**, and something outside the cluster that watches it. Try them with `sennit alert test --all`.
- [ ] **A backup of the files elsewhere**, and [copies of the metadata](#backups) by cron.
- [ ] **Try it:** stop a machine, pull a disk, and bring back a file from the backup, before you need to.

## When the power goes everywhere

A write is answered when it is on several machines, and each flushes to its disk **once a second**. So losing one machine loses nothing. When **all or most lose power in the same moment**, up to about the last second of changes can be gone, also what a program had synced:

- **A database that was being written may be damaged**, not only a second older: its files don't all go back to the same moment. Have it checked, and keep dumps of it elsewhere.
- **A file that was made or replaced in that second may be unreadable.** `sennit repair damaged` names them.
- Files that weren't changed then are untouched.

Either of these closes that gap:

- **A UPS that shuts the machines down properly.** A normal stop flushes everything. This costs no speed.
- **`flush_every = "0s"`**, in `[master]` and `[chunks]` on every machine: each write is on the disks before it is answered. With it nothing synced was lost in [six cuts](testing.md#failures-on-real-servers) that took all machines at once. That is much slower on consumer SSDs and wears them more ([figures](benchmarks.md)). It is meant for SSDs with power-loss protection, which flush quickly.

```toml
[master]
flush_every = "0s"

[chunks]
disks = ["/mnt/ssd1"]
flush_every = "0s"
```

A disk that says it has flushed and hasn't can't be found out by any setting.

## Copies

- **`--copies 3`** for what matters. With 2, one lost machine leaves a single copy until the others are made again.
- **`--write-copies`** is how many of them there are before a write is answered: 2 unless set. The others follow within moments. If a file mustn't depend on two machines even that long, set it as high as `--copies`. Then writes wait for the slowest, and fail with fewer machines than that.
- **`sennit mount --sync`** saves each new file before `close` is answered. Without it, one closed in the last moment (up to some 0.3 s) can be missing if the machine with the mount dies. A program that calls `fsync` doesn't need it.

## On the network

- **Between its own parts** everything is encrypted, and both sides prove who they are.
- **S3 and the web UI are plain HTTP unless you say otherwise.** Passwords, and the content of files, go over the network as they are. `tls = true` in `[s3]` and `[ui]` [turns HTTPS on](s3.md#https).
- **S3 clients can leave out the checksum of what they send** ("unsigned payload"), and many do over HTTPS. Over plain HTTP that means nobody notices if it is changed on the way: another reason for HTTPS.
- **NFS isn't encrypted, and believes its clients** about who their users are. Give `allow` only addresses you trust, set `root_squash = true` unless their root is to be root here too, and hold the server's [key](keys.md) to the buckets it serves. Where that isn't enough use a [mount](mount.md), which is encrypted and has a key.
- **Rights that are taken away** are gone at once with the masters, but S3 and NFS servers and the web UI can go on with what they knew for some seconds, and the web UI shows pages for as long as no master answers. Nothing can be changed then.
- **Keep SennitFS's own ports**, 7700 and 7701 in the examples, away from the internet.

## The clock of the machine

`cat /sys/devices/system/clocksource/clocksource0/current_clocksource` should say `tsc`. Some small computers have `hpet`, as the kernel found the processor's own clock to be wrong when it started. Reading the time takes over 20 times as long then, 1.3 to 1.8 µs instead of 0.06. On such a one a mount spent a fifth of its processor time on that while it stored small files. All works, only with more load. A newer BIOS may help.

## Backups

Copies and snapshots aren't backups: they are lost with the cluster. [Send](send.md) the files to another cluster, or copy them away with rsync or rclone.

If the disks of **all** masters are lost, only a copy of the metadata says which content belongs to which file. **Nothing makes one by itself.** From cron, on a machine with a master:

```bash
sennit master backup /backup/sennit.copy --keep 7 --chunk-servers --config /etc/sennitfs/node1.toml
```

Set `unused_time` in `[master]` to more than the time between two copies, such as `"26h"` for a daily one. Else content that was deleted after the copy may be gone when you need it. [Backup](backup.md) has the rest, and how to start again from one.

## When a key may have been seen

- **A part's key:** `sennit key revoke NAME`, and make another.
- **The cluster key**, or when somebody leaves who had it: [change it](keys.md#another-cluster-key) while the cluster runs.

## What hasn't been tried

- Months of use, pulling the plug (power cuts were [simulated below the file system](testing.md#failures-on-real-servers)), and disks of many terabytes.
- More than 10 million files. Everything is meant for 100 million, but on that scale one look through all chunks may take longer than the 10 minutes between two.
- Masters and chunk servers on anything but Linux. The Mac is for clients.

[What was tested](testing.md) has the details.
