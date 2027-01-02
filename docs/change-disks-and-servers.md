# Adding, removing and replacing disks and servers

You can do all of this while the cluster is in use. The commands need [a key or a configuration](cli.md). `node2`, `/mnt/hdd1` and `/dev/sdX` are examples. The configuration is `/etc/sennitfs/sennit.toml`. With the [Debian package](debian.md), the service is `sennitfs` and runs as the user `sennit`.

| | Disk | Chunk server |
| --- | --- | --- |
| Add | [a disk](#add-a-disk) | [a chunk server](#add-a-chunk-server) |
| Remove | [a disk](#remove-a-disk) | [a chunk server](#remove-a-chunk-server) |
| Replace | [a disk](#replace-a-disk) | [a chunk server](#replace-a-chunk-server) |

**Before and after each change,** `sennit status` should say that no chunks have too few copies. Work on one machine at a time.

## Maintenance: no data is moved meanwhile

```bash
sennit maintenance on       # or the button on the web UI's Servers page
sennit maintenance off      # don't forget this
```

- **Until you end it, the cluster will not rebalance storage or repair under-replicated chunks**, even if a server is down for hours. This applies to the whole cluster.
- **Files are read and written as usual.** New chunks go to the servers and disks that are up.
- **The cluster still does what you ask for:** a drained disk or server is emptied, and chunks move after you change a rule or tag.
- **A disk that really fails during maintenance isn't repaired either.** So end maintenance once you are done. `sennit status` and the web UI show that it is on.
- **After `off`**, the cluster repairs under-replicated chunks and rebalances storage again. If a server has been down for more than 5 minutes, its chunks are copied to others. Chunks move automatically to a new or replaced disk once it is more than 5 points from the average. To rebalance a smaller difference, use `sennit server balance`, or **Balance now** in the web UI, which also says if nothing can be moved.

Without maintenance, the chunks of a server or disk that is down for more than 5 minutes (`down_wait` in `[master]`) are copied to others. When it is back, the extra copies are removed, often the ones on that server or disk. So you don't need maintenance for a restart, but for longer work it avoids copying everything twice.

## Add a disk

1. **Create a filesystem and mount it.** This erases the disk:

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
4. **Give it its [tag](tags-and-archiving.md)** if you use tags: `sennit server tag node2 /mnt/hdd1 hdd`.

- **SennitFS was tested on ext4.** `-m 0` reserves no space for root, which SennitFS couldn't use. `-i 65536` creates fewer inodes, as SennitFS stores few, large files.
- **`nofail` lets the machine start without the drive.** The chunk server reports that disk as failed and continues with the others. It writes nothing into the empty folder, because that folder belongs to root. So only run the `chown` while the drive is mounted.
- **To encrypt the disk,** do that [before you create the filesystem](disk-encryption.md#add-an-encrypted-disk).
- **USB drives work**, but a cable that comes loose counts as a failed disk.
- **Before you add the first hard drive to a cluster of SSDs,** tag the SSDs and set `--copies "2 ssd"` on the buckets that should stay there. Without a rule, chunks go on any disk.

## Remove a disk

1. **Empty it:** `sennit server drain node2 /mnt/hdd1`. No new data is stored on it from then on.
2. **Wait** until `sennit status` says `drained, safe to remove`.
3. **Remove it from `disks`** in the configuration and restart SennitFS on that machine. The disk is then gone from the list.
4. **Unmount it**, and delete its line in `/etc/fstab`.

- **The other disks need space for its chunks**, on as many machines as there are copies. Chunks that fit nowhere else stay on the disk, and `status` says so. You can't empty a machine's only disk if all machines are needed for the copies.
- **If you remove the last disk with a tag**, buckets whose rule asks for that tag keep working: their chunks are on other disks, counted as "to be moved". Give those buckets another rule. Or add a disk with that tag later, and the chunks move to it automatically.
- **If you change your mind**, or the same disk comes back later, run `sennit server undrain node2 /mnt/hdd1`. The cluster remembers that the disk was being drained, and it remembers its tags.
- **To use less of a disk** without removing it, set a limit, `"/mnt/ssd1=100GB"`, and restart. If more than that is already stored on it, chunks move to other disks.

## Replace a disk

**A disk that still works:** [add](#add-a-disk) the new disk first if the machine has space for both, then [remove](#remove-a-disk) the old one. If there is only space for one, remove the old disk first. Either way, there are never fewer copies than you asked for.

**A disk that died:** you don't have to save anything from it. After 5 minutes its chunks are copied again from the other copies. You can install the new disk before or after that.

1. **Remove the old disk from `/etc/fstab`**. Install, format and mount the new one as [above](#add-a-disk), in a **new folder**, such as `/mnt/hdd2`.
2. **Replace the old folder with the new one** in `disks`, and restart SennitFS on that machine.
3. **Tag it:** a new disk has none of the old one's tags. Without `ssd` or `hdd`, a bucket that asks for that tag doesn't use it.

**To keep the same folder,** you must tell SennitFS once that the disk is new. Otherwise SennitFS assumes that the empty folder is a disk that isn't mounted, says so and doesn't use it:

```bash
systemctl stop sennitfs
sudo -u sennit sennit run --accept-new-disks
```

Make sure that the new disk is mounted before you run this. Once `sennit server list` shows the disk, stop the command with Ctrl-C and run `systemctl start sennitfs`. Then tag the disk.

## Add a chunk server

1. **Install SennitFS** on the machine, the same version as on the others: [Debian package](debian.md), [Ansible](ansible.md) or [by hand](getting-started.md).
2. **Prepare its disks** as [above](#add-a-disk).
3. **Create a key for it,** with the same name as the chunk server, on a machine that is allowed to manage the cluster. Copy the file to `/etc/sennitfs/key` on the new machine, and delete it where it was created:

   ```bash
   sennit key create node4 --role chunks      # writes node4.key
   ```

4. **Write its configuration:**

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

Chunks move to it automatically once it is more than 5 points emptier than the average, at up to 50 MB/s. `sennit server balance` starts that immediately. The new machine needs no master: three or five masters are enough for [any number of chunk servers](masters.md).

## Remove a chunk server

1. **Empty it:** `sennit server drain node2`, without a folder. The command asks for confirmation.
2. **Wait** until `sennit status` says `drained, safe to remove`.
3. **Stop SennitFS on it:** `systemctl disable --now sennitfs`. If the machine also has a master or a gateway, remove only `[chunks]` from the configuration and restart.
4. **Wait about 10 seconds,** then run `sennit server forget node2`. Before that the server still counts as up, and the command is refused.
5. **Revoke its key,** if it had its own: `sennit key revoke node2`.

- **Enough other servers must remain:** with 3 machines and 3 copies, you can't empty any of them. Add a server first, or ask for fewer copies.
- **`forget` refuses** as long as a chunk would have too few copies without that server. So you can't run it too early.
- **If the machine has a master,** [remove that](masters.md) as well. Keep most of the masters running.

**A chunk server that died** and won't come back: wait until `sennit status` shows no chunks with too few copies, then do steps 4 and 5.

## Replace a chunk server

**A server that still works:** [add](#add-a-chunk-server) the new one under another name, then [remove](#remove-a-chunk-server) the old one.

**A server that died, with its disks:** either do the same, or set up a new machine with the **same name**, which keeps the server's tags:

1. Install SennitFS and prepare the disks as for a [new server](#add-a-chunk-server), with the old configuration.
2. If the key file is gone, create a new key. Revoke the old one first, as two keys can't have the same name:

   ```bash
   sennit key revoke node2
   sennit key create node2 --role chunks
   ```

3. Start it, and tag its disks, as they are new. Chunks move to them automatically.

**The machine died, but its disks are fine:** put the disks in another machine, mount them in the same folders, and start SennitFS with the old configuration, name and key. The data on the disks is used as before. This also works if `data` was lost. If [maintenance](#maintenance-no-data-is-moved-meanwhile) is on, nothing is copied in the meantime.
