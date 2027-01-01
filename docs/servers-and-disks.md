# Servers and disks

Add a chunk server or a disk, or change a disk's limit, and chunks move by themselves until all disks are about equally full for their size. `sennit status` shows how much is left, and so does the web UI. SSDs and hard drives in one cluster need [tags](tags-and-archiving.md), or chunks go on any of them: [adding a hard drive](tags-and-archiving.md#adding-a-hard-drive).

```bash
sennit server drain node2 /mnt/ssd1   # empty one disk, or leave out the folder for the whole server
sennit status                         # "nothing there is needed any more, can be taken away"
sennit server balance                 # even out now, --stop to stop it
```

By themselves chunks only move once a disk is 5 points from the average. `server balance` does it at once and more exactly, to within 0.2 points, also with `no_balance`. The web UI has a button for it.

`drain` asks first; `--yes` skips that, for scripts. In `[master]`: `balance_percent` (5) is how far from the average a disk may be before chunks move, `balance_mbps` (50) how fast they move, and `no_balance = true` switches it off.

### Taking a disk or a server away

While all is used, and without losing a copy on the way:

1. **Empty it:** `sennit server drain node2 /mnt/hdd1`, or without the folder for the whole server. Nothing new is put there.
2. **Wait** until `sennit status` says `nothing there is needed any more, can be taken away`.
3. **Disk:** take it out of `disks` in the configuration and restart SennitFS on that machine. It is gone from the list then, and can be unmounted. **Server:** stop it, and `sennit server forget NAME`.

- **The others need room for it**, on as many machines as there are copies. What has nowhere to go stays, and `status` says so. A machine's only disk can't be emptied if all machines are needed.
- **If the last disk with a tag goes**, buckets whose rule asks for that tag go on working: their chunks are on other disks, counted as "at the wrong place". Give those buckets another rule, or add such a disk later, and they move there by themselves.
- **To change your mind**, or when the same disk comes back later: `sennit server undrain node2 /mnt/hdd1`. That it was being emptied is remembered, and so are its tags.
- **To only use less of a disk,** give a limit, `"/mnt/ssd1=100GB"`, and restart. If more is there already, chunks move to other disks.

## When it is full

Programs get "no space left on device" at once, and S3 answers 507 `InsufficientStorage`. Nothing that was written before is lost, reading goes on, and writing goes on by itself once there is room. `sennit status` says `NEARLY FULL` before, and `FULL` or `NO ROOM` when something doesn't work any more; servers say it in their logs.

A cluster is full when fewer servers have room than a chunk needs to be written to. So one large disk beside small ones can't be filled.

1. **Add a disk or a server** if you can. That helps at once.
2. **Or delete files.** Their room comes back after about 80 minutes: they are kept for an hour (`removed_time`), and then come two waits of 10 minutes each (`unused_time`, `delete_wait`). What snapshots keep stays: delete those as well (`sennit snapshot`).
3. **To have it sooner,** set `removed_time = "1m"` in `[master]` of all masters, restart them one after another, and set it back later. Programs that still have a deleted file open may then no longer read it. Leave `unused_time` and `delete_wait` alone: they protect content.
4. **If something else fills the disk,** take that away. Nothing needs to be restarted.

**Never delete anything in SennitFS's own folders.** That includes the files `reserve` and `reserve-start`: they are what deleting and starting work with when nothing else is left, and are made again by themselves.

**The masters' disks:** below 512 MiB `status` warns. Below 256 MiB a master takes no more changes that need room; with a majority of them like that all writes fail, though deleting still works. One full master alone stops nothing. Make room there and it goes on by itself.

**Draining and repair** wait when there is no room elsewhere, say so in `status`, and go on once there is.

## When something breaks

- **A chunk server is down:** reading and writing go on. After 5 minutes (`down_wait` in `[master]`) its chunks get new copies elsewhere. If it comes back, copies too many are removed later.
- **A disk died:** the same. Put in a new one with the same folder, and start the chunk server once with `--accept-new-disks`. Without that it refuses to start with an empty folder, which may be a disk that wasn't mounted.
- **All machines lost power:** the cluster starts by itself once every master is back. If one never will be, start the others once with `--trust-master-data`.
- **A master:** see [masters](masters.md). **All of them:** see [backup](backup.md).
- **Files that can't be read** as all copies are gone: `sennit repair damaged` lists them. A file whose last changes are only on chunk servers that won't come back is named by `status`; `sennit repair give-up-journal` uses it as it was last saved.

## A new version

A cluster with three masters gets a new version while it is used, one machine after another. [With Ansible](ansible.md) that is one command. By hand:

1. Put the new `sennit` on one machine and restart it there. The [Debian package](debian.md#an-upgrade) leaves the restart to you. `systemctl restart` or any `SIGTERM` will do: if the active master is there, another takes over first, in well under a second.
2. Wait until `sennit status` shows its master and chunk server up again, and no chunks with too few copies.
3. Go on with the next one. At the end the line `UPGRADE TO ... not complete` is gone.
4. Then the mounts, whenever it suits: `status` names those with another version, and what was just updated for up to a minute more. A mount has to be unmounted for it.

- **Neighbours work together:** 0.8 with 0.9, but not with 0.10. So don't leave out a version, and update the mounts before the next one.
- **There is no way back** once a machine has started the new one, as the older can't read what that stored. Make a [backup](backup.md) first.
- **New features** that the old version doesn't know can be used once all masters and chunk servers have the new one.
- **S3 and NFS servers** end what they are doing and stop. Who uses them needs another one meanwhile: several S3 servers behind a load balancer, or an address that moves. An NFS client otherwise waits until its server is back.
- **With one master** everything waits while it restarts, and with one copy of the data so does what is only on that chunk server.

