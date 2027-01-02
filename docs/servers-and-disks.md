# Servers and disks

When you add a chunk server or a disk, or change a disk's limit, chunks move automatically until all disks are about equally full for their size. `sennit status` and the web UI show how much is left to move. If one cluster has both SSDs and hard drives, use [tags](tags-and-archiving.md), or chunks are stored on any of them: see [how to add a disk](change-disks-and-servers.md#add-a-disk). [Where data is placed](placement.md) explains how disks are chosen.

```bash
sennit server drain node2 /mnt/ssd1   # empty one disk, or leave out the folder for the whole server
sennit status                         # "drained, safe to remove"
sennit server balance                 # rebalance now, --stop to stop it
```

Automatic rebalancing only starts once a disk is 5 points from the average. `server balance` starts it immediately and is more exact, to within 0.2 points. It also works with `no_balance`. In the web UI it is **Balance now** on the Servers page.

`drain` asks for confirmation. Use `--yes` to skip the question in scripts.

These settings in `[master]` control rebalancing: `balance_percent` (5) is how many percentage points a disk may be from the average before chunks move, `balance_mbps` (50) is the maximum MB per second, and `no_balance = true` turns automatic rebalancing off.

**To add, remove or replace a disk or a chunk server** step by step, and to stop data from being moved while you work, see [how to](change-disks-and-servers.md).

## When it is full

Programs immediately get "no space left on device", and S3 answers 507 `InsufficientStorage`. Nothing that was already written is lost, reading keeps working, and writing resumes automatically once there is space. `sennit status` says `NEARLY FULL` in advance, and `FULL` or `NO ROOM` when something no longer works. The servers also say so in their logs.

A cluster is full when fewer servers have space than a chunk must be written to. So one large disk beside small ones can't be filled completely.

1. **Add a disk or a server** if you can. That helps immediately.
2. **Or delete files.** Their space is free after about 80 minutes: deleted files are kept for an hour (`removed_time`), followed by two waits of 10 minutes each (`unused_time`, `delete_wait`). Files that are in a snapshot keep using space, so delete those snapshots as well (`sennit snapshot`).
3. **To free the space sooner,** set `removed_time = "1m"` in `[master]` of all masters, restart them one after another, and set it back later. Programs that still have a deleted file open may then no longer be able to read it. Don't change `unused_time` and `delete_wait`: they protect content.
4. **If something else fills the disk,** remove that. You don't need to restart anything.

**Never delete anything in SennitFS's own folders.** That includes the files `reserve` and `reserve-start`. They hold the space that SennitFS needs to delete files and to start when the disk is otherwise full, and they are recreated automatically.

**The masters' disks:** below 512 MiB of free space, `status` warns. Below 256 MiB, a master accepts no more changes that need space. If a majority of the masters are that full, all writes fail, though deleting still works. A single full master doesn't stop anything. Free some space on its disk and it continues automatically.

**Draining and repair** wait when there is no space elsewhere. `status` says so, and they continue once there is space.

## When something breaks

- **A chunk server is down:** reading and writing continue. After 5 minutes (`down_wait` in `[master]`) its chunks are copied to other servers, unless the cluster is in [maintenance](change-disks-and-servers.md#maintenance-no-data-is-moved-meanwhile). If the server comes back, extra copies are removed later.
- **A disk died:** the same happens. See [how to replace it](change-disks-and-servers.md#replace-a-disk).
- **All machines lost power:** the cluster starts automatically once every master is back. If one will never come back, start the others once with `--trust-master-data`.
- **A master failed:** see [masters](masters.md). **If all of them failed:** see [backup](backup.md).
- **Files can't be read** because all copies are gone: `sennit repair damaged` lists them. If the latest changes to a file are only on chunk servers that won't come back, `status` names the file, and `sennit repair give-up-journal` goes back to its last saved state.

## A new version

You can upgrade a cluster with three masters while it is in use, one machine after another. [With Ansible](ansible.md) that is one command. By hand:

1. Put the new `sennit` on one machine and restart SennitFS there. The [Debian package](debian.md#an-upgrade) leaves the restart to you. `systemctl restart` or any `SIGTERM` will do: if the active master is on that machine, another takes over first, in well under a second.
2. Wait until `sennit status` shows that the machine's master and chunk server are up again, and that no chunks have too few copies.
3. Continue with the next machine. After the last one, the line `UPGRADE TO ... not complete` is gone.
4. Then update the mounts, whenever it suits you. `status` names the mounts with another version. A mount you have just updated can stay on that list for up to a minute. You must unmount a mount to update it.

- **Neighbouring versions work together:** 0.8 with 0.9, but not with 0.10. So don't skip a version, and update the mounts before the next upgrade.
- **You can't go back** once a machine has started the new version, because the old version can't read what the new one stored. Make a [backup](backup.md) first.
- **New features** that the old version doesn't know can be used once all masters and chunk servers have the new version.
- **S3 and NFS servers** finish what they are doing and then stop. Their clients need another server in the meantime: several S3 servers behind a load balancer, or an address that moves. Otherwise, an NFS client waits until its server is back.
- **With only one master**, everything waits while it restarts. With only one copy of the data, anything that is only on the restarting chunk server also waits.
