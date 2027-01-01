# Possible next steps

Nothing on this page is built, unless it says so.

## Before a beta

1. **Time under real use.** It has run on real machines for days, not months. A few weeks of storing real data that also has a backup elsewhere would tell more than another test.
2. **A full cluster on real machines.** With small disks in a container, a full cluster reports it immediately, loses nothing, and continues after files are deleted ([testing](testing.md#full-disks)). On real servers small test disks filled up and nothing was lost, but freeing space again wasn't tried there. Large disks that have been in use for months may still behave differently.
3. **Pulling the plug**, on one machine and on all, and comparing all content afterwards. Killed servers, lost disks and servers, hanging disks, another cluster key and a rescue from a backup were tried on real servers. Power cuts were only simulated [just below the file system](testing.md#failures-on-real-servers).
4. **Replacing a failed disk**, following the steps in the docs, done by somebody who didn't build SennitFS.
5. **Easier upgrades.** [Debian packages](debian.md), zips, an image, Homebrew and [an Ansible role](ansible.md) are [ready](releasing.md). The zips and the packages are published on GitHub, the image isn't yet. An apt repository, for upgrades with `apt upgrade`, isn't built.
6. **Samba with real Windows and Mac clients** ([mount](mount.md#windows)).

## Disks for virtual machines

**Image files on a mount work**, raw and qcow2: `test/vm.sh`, and [databases.md](databases.md) for settings. Not tried: a real power cut, Windows guests and libvirt.

**Building our own block device isn't worth it now.** The kernel and FUSE take 63 to 87 us of a 4 KB read that takes 700 to 800 us, so the most we could gain is about 10%. A trial NBD server on the same client was no faster at reads (1,176 a second, the mount 1,250; higher is better) or at single synced writes (726 and 736). Only 16 writes at once with a sync after every 32 were faster: 5,518 a second instead of 4,099. A block device would need its own locking, reconnecting, resizing and handover for migration, which files already have. We should look at this again if it limits a real workload.

## Features left out

- **Tags:** "each copy in another rack" without naming the racks, "not on disks with a tag", refusing a write whose rule can't be met, reading from the fastest copy, more than two archiving steps, and a minimum size for archived files.
- **Snapshots** of a single folder.
- **Sending** through a proxy or one open port. At present the sender must reach every chunk server.
- **Signing in with an identity provider** (OpenID Connect), for the web UI only: S3 keys and mounts must work when the provider is unavailable. Locking somebody out at the provider wouldn't automatically revoke their keys.
- **Metrics** for mounts, and separate metrics for NFS requests.
- **Extended attributes**, which macOS and some backup programs use.

## Known weak spots

- **Two masters:** if one of them is dead, nothing can be written. Use one or three.
- **Masters in two places:** each change waits for a majority, so the place with fewer masters stops working when the link is down. To avoid that you need a third place, if only for one master.
- **A Mac as an NFS client** has only been tried in a virtual machine. A fault in macOS itself can crash the Mac with a `soft` mount or a forced unmount ([NFS](nfs.md#mac)). Testing on real Macs in daily use comes next.
- **A mount killed by `kill -9`** at the very moment it tells the kernel about a changed name could leave a program hanging. `umount -f` frees the program. This was only seen with a bug that has been fixed.
- **The first change in a very large folder after a snapshot** waits until a record has been written for each file.
- **"To be moved" is out of date** right after a bucket's rule changes, until the next full check has finished. A 0 can make it look as if everything has already moved.

## Less work

- **Writing the same small content again**, after data was moved, gives a chunk one copy too many, which is removed later. This happened for 1,463 of 3,000 files in a test. No data is at risk. The master could say which copies it doesn't need.
- **Checksums in the index:** the first 4 KB read of a chunk whose checksums aren't in memory reads the whole chunk. This happens after a restart, when there are more checksums than fit in `sums_mb`, and for chunks under 256 KB.
- **Parts of one chunk** that several readers request at the same moment are fetched once for each reader. Whole chunks are fetched only once.
- **Which copy is read:** a copy on the same machine if there is one, otherwise a random one. Servers that are slower but answer within 3 seconds are asked as often as the others. Preferring faster servers needs care, or all clients would use the same one.
- **Compacting later:** in a small trial, starting at 8% and 4% free instead of 20% and 10% wrote 2.0 bytes for each byte stored instead of 2.6. This still has to be tried on a large disk that fills up.
- **Processing changes once:** the master works out each change twice while another client holds a folder.
- **Deleting many files over S3** takes a separate change for each file.
- **The disk cache** skips data that arrives faster than the cache can write it: a quarter of 2 GB that was read at 260 MB/s.
- **100 million files:** comparing all chunks with the disks may take longer than the 10 minutes between two rounds. This still has to be measured.
- **The web UI** asks for its overview every 3 seconds. Events from the server would show changes at once.
