# How to add, remove and replace disks and chunk servers

All of it works while the cluster is used. The commands need [a key or a configuration](cli.md); `node2`, `/mnt/hdd1` and `/dev/sdX` are examples. The configuration is `/etc/sennitfs/sennit.toml`, and with the [Debian package](debian.md) the service is `sennitfs`, run by the user `sennit`.

| | Disk | Chunk server |
| --- | --- | --- |
| Add | [a disk](#add-a-disk) | [a chunk server](#add-a-chunk-server) |
| Remove | [a disk](#remove-a-disk) | [a chunk server](#remove-a-chunk-server) |
| Replace | [a disk](#replace-a-disk) | [a chunk server](#replace-a-chunk-server) |

**Before and after each:** `sennit status` should say that no chunks have too few copies. Do one machine at a time.

## Maintenance: no data is moved meanwhile

```bash
sennit maintenance on       # or the button on the web UI's page Servers
sennit maintenance off      # don't forget it
```

- **Until you end it, the cluster will not rebalance storage or repair under-replicated chunks**, even if a server is down for hours. That goes for the whole cluster.
- **Files are read and written as always.** New chunks go to the servers and disks that are up.
- **What you ask for is still done:** a drained disk or server is emptied, and after a changed rule or tag chunks move.
- **A disk that really fails meanwhile isn't repaired either.** So end it once you are done: `sennit status` and the web UI say that it is on.
- **After `off`** the cluster repairs under-replicated chunks and rebalances storage again. If a server has been down for more than 5 minutes, its chunks are copied to others. Chunks move to a new or replaced disk by themselves once it is more than 5 points from the average. For less than that: `sennit server balance`, or **Balance now** in the web UI, which also says if nothing can be moved.

Without maintenance, the chunks of a server or disk that is down for more than 5 minutes (`down_wait` in `[master]`) are copied to others. When it is back the extra copies are removed, often those on it. So for a restart it isn't needed, and for longer work it saves copying everything twice.

## Add a disk

1. **Make a filesystem and mount it.** This erases the disk:

   ```bash
   mkfs.ext4 -L sennit-hdd1 -m 0 -i 65536 /dev/sdX
   mkdir -p /mnt/hdd1
   blkid /dev/sdX            # its UUID, for the next step
   ```

   ```bash
   # in /etc/fstab
   UUID=... /mnt/hdd1 ext4 defaults,noatime,nofail,x-systemd.device-timeout=10s 0 2
   ```

   ```bash
   mount /mnt/hdd1 && chown sennit: /mnt/hdd1
   ```

2. **Add it to the configuration,** in `[chunks]`: `disks = ["/mnt/ssd1", "/mnt/hdd1"]`.
3. **Restart SennitFS on that machine:** `systemctl restart sennitfs`.
4. **Give it its [tag](tags-and-archiving.md)** if you use them: `sennit server tag node2 /mnt/hdd1 hdd`.

- **ext4 is what SennitFS was tested on.** `-m 0` keeps nothing back for root, which SennitFS can't use, and `-i 65536` makes fewer of the records for files, as it has few large ones.
- **`nofail` lets the machine start without the drive.** The chunk server reports that disk as failed and goes on with the others. It writes nothing into the empty folder, as that belongs to root: do the `chown` only while the drive is mounted.
- **USB drives work**, but a cable that comes loose is a failed disk.
- **Before the first hard drive in a cluster of SSDs,** tag the SSDs and give buckets that should stay there `--copies "2 ssd"`. Without a rule chunks go on any disk.

## Remove a disk

1. **Empty it:** `sennit server drain node2 /mnt/hdd1`. Nothing new is put there.
2. **Wait** until `sennit status` says `nothing there is needed any more, can be taken away`.
3. **Take it out of `disks`** in the configuration and restart SennitFS on that machine. It is gone from the list then.
4. **Unmount it**, and delete its line in `/etc/fstab`.

- **The others need room for it**, on as many machines as there are copies. What has nowhere to go stays, and `status` says so. A machine's only disk can't be emptied if all machines are needed.
- **If the last disk with a tag goes**, buckets whose rule asks for that tag go on working: their chunks are on other disks, counted as "at the wrong place". Give them another rule, or add such a disk later, and they move there by themselves.
- **To change your mind**, or when the same disk comes back later: `sennit server undrain node2 /mnt/hdd1`. That it was being emptied is remembered, and so are its tags.
- **To only use less of a disk,** give a limit, `"/mnt/ssd1=100GB"`, and restart. If more is there already, chunks move to other disks.

## Replace a disk

**One that still works:** [add](#add-a-disk) the new one first if there is a place for both, then [remove](#remove-a-disk) the old one. With one place, remove it first. So there are never fewer copies than asked for.

**One that died:** nothing has to be saved from it. After 5 minutes its chunks get new copies from the others. You can put in the new one before or after that.

1. **Take the old one out of `/etc/fstab`**, and put in, format and mount the new one as [above](#add-a-disk), in a **new folder**, such as `/mnt/hdd2`.
2. **Put the new folder in the place of the old one** in `disks`, and restart SennitFS on that machine.
3. **Tag it:** a new disk has none of the old one's tags, and without `ssd` or `hdd` a bucket that asks for that doesn't use it.

**To keep the same folder,** SennitFS has to be told once that the disk is a new one. Otherwise it takes an empty folder for a disk that isn't mounted, says so and doesn't use it:

```bash
systemctl stop sennitfs
sudo -u sennit sennit run --accept-new-disks
```

Stop that with Ctrl-C once `sennit server list` shows the disk, and `systemctl start sennitfs`. Be sure that the new disk is mounted before, and then tag it.

## Add a chunk server

1. **Install SennitFS** on the machine, the same version as the others: [Debian package](debian.md), [Ansible](ansible.md) or [by hand](getting-started.md).
2. **Prepare its disks** as [above](#add-a-disk).
3. **Make a key for it,** named as the chunk server, on a machine that may look after the cluster. Copy the file to `/etc/sennitfs/key` there, and delete it where it was made:

   ```bash
   sennit key create node4 --role chunks      # writes node4.key
   ```

4. **Its configuration:**

   ```toml
   name = "node4"
   key_file = "/etc/sennitfs/key"
   masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
   data = "/var/lib/sennitfs"
   listen = "10.0.0.4:7700"

   [chunks]
   disks = ["/mnt/ssd1"]
   ```

5. **Start it:** `systemctl start sennitfs`. It appears in `sennit server list` within seconds.
6. **Tag it:** `sennit server tag node4 rack=b`, and `sennit server tag node4 /mnt/ssd1 ssd`.

Chunks move to it by themselves once it is more than 5 points emptier than the average, at up to 50 MB/s, and at once with `sennit server balance`. It needs no master: three or five of those are enough for [any number of chunk servers](masters.md).

## Remove a chunk server

1. **Empty it:** `sennit server drain node2`, with no folder. It asks first.
2. **Wait** until `sennit status` says `nothing there is needed any more, can be taken away`.
3. **Stop it there:** `systemctl disable --now sennitfs`. If the machine has a master or a gateway too, take only `[chunks]` out of the configuration and restart.
4. **Some 10 seconds later:** `sennit server forget node2`. Before that it still counts as up, and is refused.
5. **Its key:** `sennit key revoke node2`, if it had one of its own.

- **There have to be enough others:** with 3 machines and 3 copies none can be emptied. Add one first, or ask for fewer copies.
- **`forget` refuses** as long as a chunk would have too few copies without that server. So it can't be done too early.
- **With a master on it,** [take that out](masters.md) as well. Keep most of the masters running.

**One that died** and won't come back: wait until `sennit status` shows no chunks with too few copies, then steps 4 and 5.

## Replace a chunk server

**One that still works:** [add](#add-a-chunk-server) the new one under another name, then [remove](#remove-a-chunk-server) the old one.

**One that died, with its disks:** either the same, or a new machine with the **same name**, which keeps the server's tags:

1. Install SennitFS and prepare the disks as for a [new one](#add-a-chunk-server), with the old configuration.
2. The key, if the file is gone. The old one has to be revoked first, as two can't have one name:

   ```bash
   sennit key revoke node2
   sennit key create node2 --role chunks
   ```

3. Start it, and tag its disks: they are new ones. Chunks move there by themselves.

**The machine died, but its disks are fine:** put them in another one, mount them in the same folders, and start it with the old configuration, name and key. What is on them is used as before. That also works if `data` was lost. With [maintenance](#maintenance-no-data-is-moved-meanwhile) on, nothing is copied meanwhile.
