# To consider next

Not built, unless it says so.

## Before a beta

1. **Time under real use.** It has run on real machines for days, not months. A few weeks as the storage of something with a backup elsewhere tells more than another test.
2. **A full cluster on real machines.** With small disks in a container it says so at once, loses nothing, and goes on after deleting ([testing](testing.md#full-disks)). On real servers small test disks filled up, and nothing was lost, but making room again wasn't tried there. Large disks that were in use for months may still be different.
3. **Pulling the plug**, on one machine and on all, and comparing all content after. Killed servers, lost disks and servers, hanging disks, another cluster key and a rescue from a backup were tried on real servers, power cuts only [just below the file system](testing.md#failures-on-real-servers).
4. **A failed disk replaced**, step by step in the docs, by somebody who hasn't built this.
5. **Packages:** a `.deb` with a systemd unit, and defaults that suit three small machines. Until then [an Ansible role](ansible.md) installs and upgrades. [Zips, an image and Homebrew](releasing.md) are ready, but nothing is published yet.
6. **Samba with real Windows and Mac clients** ([mount](mount.md#windows)).

## Disks for virtual machines

**Image files on a mount work**, raw and qcow2: `test/vm.sh`, and [databases.md](databases.md) for settings. Not tried: a real power cut, Windows guests and libvirt.

**A block device of our own isn't worth it now.** The kernel and FUSE take 63 to 87 us of a 4 KB read that takes 700 to 800 us, so about 10% can be gained at most. A trial NBD server on the same client was no faster at reads (1,176 a second, the mount 1,250; higher is better) or at single synced writes (726 and 736). Only 16 writes at once with a sync after every 32 were faster: 5,518 a second in place of 4,099. It would need its own locking, reconnecting, resizing and handover for migration, which files have already. To be looked at again if a real load is held up there.

## Features left out

- **Tags:** "each copy in another rack" without naming the racks, "not on disks with a tag", refusing a write whose rule can't be met, reading from the fastest copy, more than two steps for archiving, and a least size for archived files.
- **Snapshots:** of one folder, and ones that not even an admin can delete before their time.
- **Sending:** through a proxy or one open port (now the sender has to reach every chunk server).
- **Signing in with an identity provider** (OpenID Connect), for the web UI only: S3 keys and mounts have to work when it is away. A key wouldn't end by itself when somebody is locked out there.
- **Metrics** of mounts, and of NFS requests by themselves.
- **Extended attributes**, which macOS and some backup programs use.

## Known weak spots

- **Two masters:** with one of them dead nothing can be written. Use one or three.
- **Masters in two places:** each change waits for a majority, so the place with fewer stops when the link is down. That needs a third place, if only for one master.
- **A Mac as an NFS client** was only tried in a virtual machine. A fault in macOS itself can crash the Mac with a `soft` mount or a forced unmount ([NFS](nfs.md#mac)). Real Macs in daily use come next.
- **A mount killed by `kill -9`** in the very moment that it tells the kernel of a changed name could leave a program hanging. `umount -f` frees it. Only seen with a fault that is gone.
- **The first change in a very large folder after a snapshot** waits until a record for each file is written.
- **"At the wrong place" is out of date** right after a bucket's rule changes, until the next full check has ended. 0 can look like finished.

## Less work

- **The same small content written again**, after data was moved, gives a chunk one copy too many, which is removed later: 1,463 of 3,000 files in a test. Nothing is at risk. The master could say which copies it doesn't need.
- **Checksums in the index:** the first 4 KB read of a chunk whose checksums aren't in memory reads all of it: after a restart, beyond `sums_mb`, and for chunks under 256 KB.
- **Parts of one chunk** that several ask for at the same moment are got once for each. Whole chunks are got once.
- **Which copy is read:** one on the same machine, and otherwise any at random. Servers that are slower but answer within 3 seconds are asked as often as others. Preferring those that answer sooner needs care, or all clients go to the same one.
- **Compacting later:** starting at 8% and 4% free, not 20% and 10%, wrote 2.0 bytes for each byte stored, not 2.6, in a small trial. To be tried on a large disk that fills up.
- **Looking up once:** the master works each change out twice while another client holds a folder.
- **Deleting many files over S3** is one change for each.
- **The disk cache** leaves out what comes faster than it is written: a quarter of 2 GB read at 260 MB/s.
- **100 million files:** comparing all chunks with the disks may take longer than the 10 minutes between two rounds. To be measured.
- **The web UI** asks for its overview every 3 seconds. Events from the server would show changes at once.
