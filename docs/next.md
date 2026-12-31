# To consider next

Thoughts only: nothing here is built or tested. The order is what I would do first.

## 0. Before a beta

What others would need before they trust it with files they care about:

1. **Time under real use.** It has run on real machines for days, not months. A few weeks as the storage of something with a backup elsewhere tells more than another test.
2. **Upgrading without stopping everything.** Until now all parts are stopped and started together. A release needs one part at a time, at least from one patch version to the next, and a test of it.
3. **Being told when something is wrong.** `status` and the UI show it to who looks. Metrics for Prometheus, and an exit code of `sennit status` for monitoring, would show it to who doesn't: a master or disk that is down, chunks with too few copies, a disk nearly full.
4. **A full cluster.** What programs, masters and compaction do when all disks are full, and that deleting gets it going again, needs a test of its own.
5. **Losing a disk, a server and power on real machines**, not only in containers: pull the plug on one and on all, and compare all content after.
6. **A failed disk replaced**, step by step in the README, by somebody who hasn't built this.
7. **Packages:** a systemd unit, `.deb` and an image, with defaults that suit three small machines, and releases that are signed.
8. **A licence**, and what is to become of the parts that came from elsewhere.
9. **A new cluster key for a running cluster.** There is no way yet.
10. **Two masters:** with one of them dead nothing can be written. The README should say three from the start.

## 1. More for tags

Tags, rules, and archiving are built: see the README. Left out:

- **"Each copy in another rack", whichever racks there are.** Now racks have to be named. Tags like `rack=1` allow for it, without giving new ones.
- **Not on disks with a tag.**
- **Refusing a write that a rule can't be met for**, for "must be in two places".
- **Reading from the faster of the copies.** With `1 ssd, 2 hdd` a client picks any of the three.
- **More steps than one**, such as SSD, then HDD, then HDD elsewhere.
- **A least size for archived files.** Many small ones fit in little space, and disks that turn are at their worst with them.

Between data centres each change waits for a majority of masters. With masters in two places, the one with fewer stops when the link is down. That needs a third place, if only for one master.

## 1b. Writing again what is there already

Chunks up to 64 KiB are uploaded without asking first where they are, to the servers that follow from their hash. After evening out, draining, or a server that was away, the copies may be on others. Writing the same content again then gives such a chunk one copy too many, which is removed later: in a test 1,463 of 3,000 files, written again through a new mount. Nothing is at risk, but it is traffic and wear for nothing, and it undoes part of the evening out. The master could answer a change with which of the new copies it doesn't need, and the least worn way is to ask first where many chunks of a folder turn out to be there.

## 1c. Snapshots that go by themselves

Copies of a folder or bucket that nobody can change, and that are removed when they reach an age. Nothing of this is built.

- **On `sennit clone` of a whole folder**, which is one log entry and shares all content. A snapshot would be such a copy in `.snapshots/TIME` of the same bucket, marked read-only for everybody, which the masters enforce, with the time when it goes. The active master makes and removes them by the rule of the bucket, such as every day, for 30 days.
- **It should stay unfilled.** Today the active master writes a record for each file of a copy soon after it was made: with 400,000 files and 30 snapshots 12 million records. It needn't. What is changed in the source has its folder filled first anyway, so a snapshot that is left alone costs only the folders that changed since, and those that somebody looks into.
- **To be solved for that**: a folder that didn't change for 30 snapshots is like the source in all 30, and the first change would fill it 30 times. Each snapshot has to be like the next one instead, and only the newest like the source.
- **Another bucket** can't be done in one entry: each file is copied, though without content if the number of copies and the chunk size allow. So a snapshot belongs in the same bucket.
- It takes room for whatever changed or was deleted, until it goes. It is no backup: it is lost with the cluster.
- To decide: whether an admin may remove one before its time.

## 1d. Sending to another cluster

`rsync` between a mount of each cluster works today. It looks at every file on both sides each time, and reads and sends changed files as a whole or compares them block by block.

A command of its own, `sennit send BUCKET/PATH --to CLUSTER`, could do much less, once there are snapshots:

- **What changed** is known from two snapshots, without looking at the rest.
- **Content**: chunks are named by their hash, so the other side says which it lacks. Only those are sent, compressed as they are stored. For that both buckets need the same chunk size.
- **The other side** gets a snapshot that is there whole or not at all, can keep it for longer than the source does, and goes on where it was cut off. It is asked with a token of a user there, for one bucket.
- It doesn't need to be always connected, and neither cluster depends on the other.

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

- **An image file on a mount works already**, with `cache=none` in qemu. Since small changes are kept as layers it should be usable. `qemu-img bench` ran on the mount earlier; no VM was booted from it yet, so that is the first thing to try.
- **A block device** would save the way through the kernel's file system. `sennit nbd BUCKET/FILE` would be the smallest step: Linux and qemu both speak NBD, and the client has all it needs. Each disk stays a normal file, so it can be cloned with `sennit clone` in an instant, which is also a snapshot.
- **It needs a guard so that a disk isn't used twice.** The locks that exist do for that: one on the whole file, held while it is attached. Writes from one whose lock is lost are refused already.
- Discard has to make holes, so that space freed in the VM is freed here. The metadata has holes; there is no request yet to make one.
- How fast it is over the real network decides if it is worth it: each synced write waits for two or three round trips.

## Smaller things that came up

- A mount killed by `kill -9` in the very moment that it tells the kernel of a changed name, while a program makes a file in that folder, could leave both hanging in the kernel. `umount -f` on the mount point frees them. Not seen but with a fault in the mount that is gone, which made that moment last. A small guard process could do it.

- Fair waiting for locks.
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
