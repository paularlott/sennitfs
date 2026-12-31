# To consider next

Thoughts only: nothing here is built or tested. The order is what I would do first.

## 0. Before a beta

What others would need before they trust it with files they care about:

1. **Time under real use.** It has run on real machines for days, not months. A few weeks as the storage of something with a backup elsewhere tells more than another test.
2. **Upgrading two versions that really differ.** Going from one version to the next while in use works ([servers and disks](servers-and-disks.md#a-new-version)), but was only tried with a next one that does nothing new.
3. **Being told when something is wrong.** `status` and the UI show it to who looks. Metrics for Prometheus, and an exit code of `sennit status` for monitoring, would show it to who doesn't: a master or disk that is down, chunks with too few copies, a disk nearly full.
4. **A full cluster.** What programs, masters and compaction do when all disks are full, and that deleting gets it going again, needs a test of its own.
5. **Losing a disk, a server and power on real machines**, not only in containers: pull the plug on one and on all, and compare all content after.
6. **A failed disk replaced**, step by step in the docs, by somebody who hasn't built this.
7. **Packages:** a systemd unit and a `.deb`, with defaults that suit three small machines. [Zips, an image and Homebrew](releasing.md) are ready, but nothing is published yet.
8. **A new cluster key for a running cluster.** There is no way yet.
9. **Two masters:** with one of them dead nothing can be written. [Getting started](getting-started.md) says so.

## 1. More for tags

Tags, rules, and archiving are built: see [tags-and-archiving.md](tags-and-archiving.md). Left out:

- **"Each copy in another rack", whichever racks there are.** Now racks have to be named. Tags like `rack=1` allow for it, without giving new ones.
- **Not on disks with a tag.**
- **Refusing a write that a rule can't be met for**, for "must be in two places".
- **Reading from the faster of the copies.** With `1 ssd, 2 hdd` a client picks any of the three.
- **More steps than one**, such as SSD, then HDD, then HDD elsewhere.
- **A least size for archived files.** Many small ones fit in little space, and disks that turn are at their worst with them.

Between data centres each change waits for a majority of masters. With masters in two places, the one with fewer stops when the link is down. That needs a third place, if only for one master.

## 1b. Writing again what is there already

Chunks up to 64 KiB are uploaded without asking first where they are, to the servers that follow from their hash. After evening out, draining, or a server that was away, the copies may be on others. Writing the same content again then gives such a chunk one copy too many, which is removed later: in a test 1,463 of 3,000 files, written again through a new mount. Nothing is at risk, but it is traffic and wear for nothing, and it undoes part of the evening out. The master could answer a change with which of the new copies it doesn't need, and the least worn way is to ask first where many chunks of a folder turn out to be there.

## 1c. More for snapshots and sending

Both are built: see [snapshots.md](snapshots.md) and [send.md](send.md). Left out:

- **A snapshot of one folder.** They are of whole buckets.
- **Snapshots that not even an admin can delete before their time**, against somebody who got hold of an admin's key.
- **Sending through a proxy or one open port.** The sender has to reach every chunk server of the other cluster.
- **Asking which chunks the other side has** before sending a new file: a file that was only renamed here is found by its number, but one copied from elsewhere is sent though its content may be there.
- **The first change in a folder with very many files** after a snapshot waits until a record for each is written. It could be done bit by bit.

## 2. An identity provider, such as Quisora or authentik

It would work for signing in to the web UI, with OpenID Connect. Users and their tokens as they are now stay underneath: S3 signs with a secret that both sides know, and a mount has to work when the provider doesn't, all the more if the provider keeps its data on it.

| | Quisora | authentik |
| --- | --- | --- |
| Web UI access | A role, group or tag | A group, or a claim of one's own |
| Buckets, uid and gid | `authorization_details`: JSON for a user or group, in access tokens only. No field for uid and gid otherwise | A claim made by a "scope mapping" from attributes of the user |
| Somebody is locked out | Tells the application (back-channel logout) | The same, as a preview |
| Groups change | Seen at the next refresh, tokens last 10 minutes | Can also push users and groups (SCIM) |

This is from their documentation and Quisora's code. Nothing was tried.

- **The smallest useful step**: a button in the web UI that signs in with the provider, and a setting that says which group gets `read` and which `write`. A user is made at the first sign-in, and is known by the provider's `sub` from then on.
- **Buckets, uid and gid from a claim** would be the next, with a setting for its name, as each provider has another.
- **S3 keys and tokens** are then made in the web UI by whoever signed in. AWS's answer for S3, `AssumeRoleWithWebIdentity`, gives keys that end after an hour, and is more work.
- **The catch**: a key or token doesn't end when somebody is locked out at the provider, unless SennitFS hears of it. Quisora doesn't push users, so its message at logout has to be believed, or the user be asked about now and then.
- The account in `[ui]` stays for when the provider is away.

## 3. Disks for virtual machines

- **An image file on a mount works already**, with `cache=none` in qemu. How fast such a load is on a file is in [databases.md](databases.md). `qemu-img bench` ran on the mount earlier; no VM was booted from it yet, so that is the first thing to try.
- **A block device** would save the way through the kernel's file system. `sennit nbd BUCKET/FILE` would be the smallest step: Linux and qemu both speak NBD, and the client has all it needs. Each disk stays a normal file, so it can be cloned with `sennit clone` in an instant, which is also a snapshot.
- **It needs a guard so that a disk isn't used twice.** The locks that exist do for that: one on the whole file, held while it is attached. Writes from one whose lock is lost are refused already.
- Discard has to make holes, so that space freed in the VM is freed here. The metadata has holes; there is no request yet to make one.
- How fast it is over the real network decides if it is worth it: each synced write waits for two or three round trips.

## Smaller things that came up

- A mount killed by `kill -9` in the very moment that it tells the kernel of a changed name, while a program makes a file in that folder, could leave both hanging in the kernel. `umount -f` on the mount point frees them. Not seen but with a fault in the mount that is gone, which made that moment last. A small guard process could do it.

- Fair waiting for locks.
- **Less work, found in a look through everything on 2026-12-31 and not done yet:**
  - The first 4 KB read of a chunk whose checksums aren't in memory reads and checks the whole chunk. They fit for some 50 GB of a disk
    with 1 MiB chunks and 13 GB with 64 KiB, and are gone after a restart. `sums_mb` raises that. They could be kept in the index.
  - Packs are compacted from 25% unused on once a disk has less than 20% free, and from 10% below 10%. In a small trial with a disk 70%
    full, thresholds of 8% and 4% free wrote 2.0 bytes for each byte stored in place of 2.6. To be tried on a large disk that fills up
    before it is changed, as it leaves less room for bursts.
  - The master works each change out twice while any other client holds a folder. For small changes of a file one lookup would do, but
    if that missed a folder somebody would see an old name.
  - Deleting many files over S3 at once is one change for each.
  - With 100 million files, comparing all chunks with the disks may take longer than the 10 minutes between two rounds. To be measured.
- Right after a bucket's rules by tags change, "at the wrong place" still shows what the last full check found, so 0 can look like
  finished. It should say that the check isn't through yet, until one that began after the change has ended.
- The disk cache leaves out what comes faster than it is written (32 MB may wait), so that no reader waits. Reading 2 GB at about
  260 MB/s left out a quarter. Find out what holds the writing up: compressing, the disk, or tidying.
- The web UI asks for its overview every 3 seconds while its tab is seen. Events from the server would show drains and
  rebalancing at once, and one look at the state could serve all pages.
- **A Mac as an NFS client.** macOS 27.2 mounts it as an ordinary user with `vers=4.0,soft,intr,noresvport`, and files, names, links,
  extended attributes, locks, SQLite and `cp -R` worked. Then the whole Mac crashed, in Apple's NFS driver, in a test that wrote
  and synced small files over 4.0 while a master and maybe a chunk server were killed. A 3 mount was there too. It is a fault of
  macOS, but something in our answers may lead to it. Find out what in a macOS virtual machine, never on somebody's own Mac.
  `cp -R` is slow, as macOS makes a second file, `._name`, for its attributes: `cp -RX` took half the time. Named attributes in
  NFSv4 would save those.

- **A large file written still faster.** The changes that one save makes overlap: the content of the next is uploaded while one is
  being made. Two saves of a file don't, so the network is idle for a moment between them. For that a save would have to take in
  what is written while it goes on, but for a chunk that is only partly written yet, and free the memory of what is done bit by bit.
