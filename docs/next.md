# To consider next

Not built, unless it says so.

## Before a beta

1. **Time under real use.** It has run on real machines for days, not months. A few weeks as the storage of something with a backup elsewhere tells more than another test.
2. **Upgrading between two versions that really differ.** It works while in use ([servers and disks](servers-and-disks.md#a-new-version)), but was only tried with a next one that does nothing new.
3. **A full cluster on real machines.** With small disks in a container it says so at once, loses nothing, and goes on after deleting ([testing](testing.md#full-disks)). Large disks that were in use for months may still be different.
4. **Losing a disk, a server and power on real machines**, not only in containers: pull the plug on one and on all, and compare all content after.
5. **A failed disk replaced**, step by step in the docs, by somebody who hasn't built this.
6. **Packages:** a systemd unit and a `.deb`, with defaults that suit three small machines. [Zips, an image and Homebrew](releasing.md) are ready, but nothing is published yet.
7. **A new cluster key for a running cluster.** There is no way yet.
8. **Samba with real Windows and Mac clients** ([mount](mount.md#windows)).

## Disks for virtual machines

- **An image file on a mount works already**, with `cache=none` in qemu. How fast such a load is on a file is in [databases.md](databases.md). `qemu-img bench` ran on the mount earlier; no VM was booted from it yet, so that is the first thing to try.
- **A block device** would save the way through the kernel's file system. `sennit nbd BUCKET/FILE` would be the smallest step: Linux and qemu both speak NBD, and the client has all it needs. Each disk stays a normal file, so it can be cloned with `sennit clone` in an instant, which is also a snapshot.
- **It needs a guard so that a disk isn't used twice.** The locks that exist do for that: one on the whole file, held while it is attached. Writes from one whose lock is lost are refused already.
- Discard has to make holes, so that space freed in the VM is freed here. The metadata has holes; there is no request yet to make one.
- How fast it is over the real network decides if it is worth it: each synced write waits for two or three round trips.

## Features left out

- **Tags:** "each copy in another rack" without naming the racks, "not on disks with a tag", refusing a write whose rule can't be met, reading from the fastest copy, more than two steps for archiving, and a least size for archived files.
- **Snapshots:** of one folder, and ones that not even an admin can delete before their time.
- **Sending:** through a proxy or one open port (now the sender has to reach every chunk server), and asking which chunks the other side has.
- **Signing in with an identity provider** (OpenID Connect), for the web UI only: S3 keys and mounts have to work when it is away. A key wouldn't end by itself when somebody is locked out there.
- **Metrics** of mounts, and of NFS requests by themselves.
- **Extended attributes**, which macOS and some backup programs use.

## Known weak spots

- **Two masters:** with one of them dead nothing can be written. Use one or three.
- **Masters in two places:** each change waits for a majority, so the place with fewer stops when the link is down. That needs a third place, if only for one master.
- **A Mac as an NFS client crashed.** macOS 27.2 went down as a whole, in Apple's NFS driver, in a test that wrote small files over 4.0 while a master was killed. Find out in a virtual machine what in our answers leads to it, never on somebody's own Mac.
- **A mount killed by `kill -9`** in the very moment that it tells the kernel of a changed name could leave a program hanging. `umount -f` frees it. Only seen with a fault that is gone.
- **The first change in a very large folder after a snapshot** waits until a record for each file is written.
- **"At the wrong place" is out of date** right after a bucket's rule changes, until the next full check has ended. 0 can look like finished.

## Less work

- **The same small content written again**, after data was moved, gives a chunk one copy too many, which is removed later: 1,463 of 3,000 files in a test. Nothing is at risk. The master could say which copies it doesn't need.
- **Checksums in the index:** the first 4 KB read of a chunk whose checksums aren't in memory reads all of it. `sums_mb` helps until a restart.
- **Compacting later:** starting at 8% and 4% free, not 20% and 10%, wrote 2.0 bytes for each byte stored, not 2.6, in a small trial. To be tried on a large disk that fills up.
- **Looking up once:** the master works each change out twice while another client holds a folder.
- **Deleting many files over S3** is one change for each.
- **The disk cache** leaves out what comes faster than it is written: a quarter of 2 GB read at 260 MB/s.
- **Large files:** two saves of one file don't overlap yet, so the network is idle for a moment between them.
- **100 million files:** comparing all chunks with the disks may take longer than the 10 minutes between two rounds. To be measured.
- **The web UI** asks for its overview every 3 seconds. Events from the server would show changes at once.
