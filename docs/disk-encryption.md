# Encrypting the disks

SennitFS doesn't encrypt what it stores. To protect it from somebody who gets hold of a disk, put **LUKS**, the disk encryption of Linux, under it. SennitFS needs no setting for this: it sees an ordinary folder. S3, NFS and mounts work as before, and identical chunks are still stored once.

**This page wasn't tested with SennitFS yet.** Try the steps on one machine first, including a restart. The examples are for Debian and Ubuntu with the [package](debian.md), as root. `node2`, `/mnt/hdd1`, `hdd1_crypt` and `/dev/sdX` are examples.

## What it protects against

| | Protected |
| --- | --- |
| A disk that is stolen, sold, thrown away or sent back under warranty | Yes, if the key isn't on it |
| A whole machine that is stolen | Depends on [how it unlocks](#how-a-disk-is-unlocked) |
| Somebody who is logged in as root on a running machine | No: the disks are unlocked |
| Somebody who listens on the network | No: see [the network](production.md#on-the-network), and turn on HTTPS for S3 |

If you don't trust the people who run the servers, encrypt files before they reach SennitFS, for example with `rclone crypt`. Those files can then only be read with that program and its key, also through NFS and mounts.

## What to encrypt

| Where | What is there |
| --- | --- |
| The folders in `disks` | The content of files, journals, and [backups of the metadata](backup.md) made with `--chunk-servers` |
| `data`, usually `/var/lib/sennitfs`, on machines with a master | The names of files and folders, users, and which chunks belong to which file |
| `/etc/sennitfs` | Keys. The cluster key opens everything, including the S3 secrets in the metadata |
| The folders in `disk_cache` and `--disk-cache`, also on clients | Content of files |
| Swap | Whatever was in memory |
| Where you keep backups of the metadata | The same as in `data` |

**The simplest way** to cover everything except the disks for chunks is to encrypt the system disk when you install the machine. The installers of Debian and Ubuntu offer this. The rest of this page is about the other disks, and [`data` on a disk of its own](#the-data-folder).

## How a disk is unlocked

A machine that restarts needs the key before it can use the disk. Choose this first:

| Way | The machine starts by itself | A stolen disk | A stolen machine |
| --- | --- | --- | --- |
| **Passphrase**, typed after each start | No | Safe | Safe once it is switched off |
| **Key file** on the system disk | Yes | Safe, unless the system disk goes with it | Safe only if the system disk is encrypted and doesn't unlock itself |
| **TPM**, a chip in the machine | Yes | Safe | Not safe: it unlocks itself for the thief too |
| **Tang**, a small server on your network | Yes, if it can reach Tang | Safe | Safe, unless the Tang server is stolen too |

- **After 5 minutes without a disk, its chunks are copied to others** (`down_wait` in `[master]`). If somebody has to type a passphrase, turn on [maintenance](change-disks-and-servers.md#maintenance-no-data-is-moved-meanwhile) before a planned restart.
- **After a power cut everywhere, all machines are locked at the same time.** With passphrases, nothing works until somebody has unlocked enough of them. If the masters' `data` is encrypted, the cluster may need [every master](servers-and-disks.md#when-something-breaks).
- **Keep Tang outside the cluster:** not on a machine that needs it to start, and not with its files on SennitFS.

**Always have a second way in.** Every disk also gets a passphrase that is stored safely away from the cluster. Without any key, what is on the disk is gone, and nobody can help you.

## Add an encrypted disk

This takes the place of step 1 of [adding a disk](change-disks-and-servers.md#add-a-disk).

1. **Encrypt the disk and unlock it.** This erases the disk. The passphrase you choose is the second way in:

   ```bash
   apt install cryptsetup
   cryptsetup luksFormat --type luks2 /dev/sdX
   cryptsetup open /dev/sdX hdd1_crypt
   ```

2. **Keep a copy of the header**, away from this machine. If the header is damaged, no key opens the disk without this copy. Anyone who has the copy and one of the keys of that time can open the disk, even if you have changed the key since.

   ```bash
   cryptsetup luksHeaderBackup /dev/sdX --header-backup-file node2-hdd1.luks
   ```

3. **Create the filesystem** on the unlocked disk, not on `/dev/sdX`:

   ```bash
   mkfs.ext4 -L sennit-hdd1 -m 0 -i 65536 /dev/mapper/hdd1_crypt
   mkdir -p /mnt/hdd1
   cryptsetup luksUUID /dev/sdX      # for the next step
   ```

4. **Say how it is unlocked** with one line in `/etc/crypttab`: see [below](#unlock-it-automatically). For a passphrase that you type yourself:

   ```bash
   # in /etc/crypttab
   hdd1_crypt UUID=... none luks,noauto
   ```

5. **Mount it:**

   ```bash
   # in /etc/fstab
   /dev/mapper/hdd1_crypt /mnt/hdd1 ext4 defaults,noatime,nofail,x-systemd.device-timeout=60s 0 2
   ```

   ```bash
   systemctl daemon-reload
   mount /mnt/hdd1 && chown sennit: /mnt/hdd1
   ```

6. **Continue with step 2** of [adding a disk](change-disks-and-servers.md#add-a-disk): the configuration, a restart and the tag.
7. **Restart the machine** and check with `sennit status` that the disk comes back. Do this before you rely on it.

**If the disk is still locked when SennitFS starts,** the chunk server reports it as failed, continues with its other disks, and writes nothing into the empty folder. It tries again every few seconds, so once you have unlocked and mounted the disk, it is used without a restart:

```bash
cryptsetup open /dev/sdX hdd1_crypt
mount /mnt/hdd1
```

Never use `--accept-new-disks` for a disk that is only locked. It says that the disk was replaced.

## Unlock it automatically

Each of these adds a key to the disk. The passphrase keeps working. Afterwards, the line in `/etc/crypttab` takes the place of the one in step 4.

**A key file.** Only useful if the key isn't on the disk it opens:

```bash
install -d -m 700 /etc/cryptsetup-keys.d
(umask 077 && head -c 64 /dev/urandom > /etc/cryptsetup-keys.d/hdd1_crypt.key)
cryptsetup luksAddKey /dev/sdX /etc/cryptsetup-keys.d/hdd1_crypt.key
```

```bash
# in /etc/crypttab
hdd1_crypt UUID=... /etc/cryptsetup-keys.d/hdd1_crypt.key luks,nofail
```

**The TPM.** The key only works in this machine, and here only while Secure Boot is set as it is now (`7`). After a change to that, use the passphrase and enroll the TPM again:

```bash
systemd-cryptenroll --tpm2-device=auto --tpm2-pcrs=7 /dev/sdX
```

```bash
# in /etc/crypttab
hdd1_crypt UUID=... none luks,nofail,tpm2-device=auto
```

Some versions have this in packages of their own, such as `systemd-cryptsetup` and `tpm2-tools`.

**Tang**, with the package `tang` on the other machine and its address in place of `10.0.0.9`. Compare the fingerprint that the command shows with that of the Tang server:

```bash
apt install clevis clevis-luks clevis-systemd
clevis luks bind -d /dev/sdX tang '{"url":"http://10.0.0.9"}'
systemctl enable clevis-luks-askpass.path
```

```bash
# in /etc/crypttab
hdd1_crypt UUID=... none luks,nofail,_netdev
```

Add `_netdev` to the options in `/etc/fstab` too.

## Encrypt disks that are in use

LUKS goes under the filesystem, so the disk is emptied, encrypted and filled again. The cluster stays in use. Do **one disk at a time**, and begin only when `sennit status` says that no chunks have too few copies.

1. [Remove the disk](change-disks-and-servers.md#remove-a-disk), which moves its chunks to others first. There are never fewer copies than you asked for.
2. [Encrypt it](#add-an-encrypted-disk), and add it again in a **new folder**, such as `/mnt/hdd1c`. Tag it again if you use tags.
3. Wait until `sennit status` shows that nothing is left to move, then continue with the next disk.

**If the other disks have no space for its chunks**, or all machines are needed for the copies, the disk can't be emptied. Add a disk or a server for the time being.

**What was on the disk before can still be read** until it is overwritten: `luksFormat` only writes the beginning. To prevent that, overwrite the disk before you encrypt it. This erases it, and takes hours on a large hard drive:

```bash
shred -v -n 1 /dev/sdX
```

On an SSD even this can miss something, as the drive keeps spare space that can't be reached. Use the secure erase of its maker for that.

## The data folder

If the system disk isn't encrypted, put `/var/lib/sennitfs` on an encrypted disk or partition of its own. Prepare it as [above](#add-an-encrypted-disk), but leave out `-m 0 -i 65536` for `mkfs.ext4`, and use `/var/lib/sennitfs` as its folder in `/etc/fstab`.

**SennitFS must not start before this folder is mounted.** It would find an empty folder, and a master with an empty folder has lost its data: it has to recover from the others, and **a cluster with only one master would begin as a new, empty one**. This makes the service wait, and not start at all without it:

```bash
systemctl edit sennitfs
```

```ini
[Unit]
RequiresMountsFor=/var/lib/sennitfs
```

If the disk was locked when the machine started, unlock it and run `systemctl start sennitfs`.

**To move a folder that is in use,** do this on one machine after another, and make a [backup of the metadata](backup.md) first. Here the new filesystem is `/dev/mapper/data_crypt`, and its line is in `/etc/fstab` already:

```bash
systemctl stop sennitfs
mount /dev/mapper/data_crypt /mnt
cp -a /var/lib/sennitfs/. /mnt/
umount /mnt
mv /var/lib/sennitfs /var/lib/sennitfs.old
mkdir /var/lib/sennitfs
systemctl daemon-reload
mount /var/lib/sennitfs
systemctl start sennitfs
```

1. **Copy only while SennitFS is stopped**, and don't start it from the old folder afterwards: a master with old data is [dangerous](design.md#masters-that-come-back-with-old-data).
2. Wait until `sennit status` shows that the machine's master is up again, before you continue with the next.
3. Delete `/var/lib/sennitfs.old` once all is well. What was there can still be read from the disk until it is overwritten.

`/etc/sennitfs` stays on the system disk, with the keys in it. If that disk isn't encrypted, whoever steals it has the keys, and can use them if they can reach the cluster. [Revoke or change them](production.md#when-a-key-may-have-been-seen) if that happens.

## Good to know

- **Speed:** processors with AES instructions, which is nearly all of today's for PCs and servers, usually encrypt faster than a disk writes. Some small computers, such as the Raspberry Pi 4, don't have them. `cryptsetup benchmark` shows what a machine can do. How much slower SennitFS gets wasn't measured.
- **TRIM for SSDs** doesn't get through LUKS unless you add `discard` to the options in `/etc/crypttab`. It helps the SSD, but shows a thief which parts of the disk are empty.
- **Changing a passphrase** (`cryptsetup luksChangeKey /dev/sdX`) doesn't write the data again. Somebody who had the old passphrase and a copy of the header can still open the disk.
- **Removing a disk** works as [without encryption](change-disks-and-servers.md#remove-a-disk). After you unmount it, run `cryptsetup close hdd1_crypt` and delete its line in `/etc/crypttab`.
- **A disk you no longer need:** `cryptsetup erase /dev/sdX` destroys all its keys, and with them the content. Delete the copies of its header as well.
- **Moving disks to another machine** works as [without encryption](change-disks-and-servers.md#replace-a-chunk-server), but take their lines in `/etc/crypttab` along. A key in a TPM doesn't move, so you need the passphrase.
- **Another cluster** that you [send](send.md) files to needs its own encryption.
