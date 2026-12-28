# Sennit: design

Sennit is LAN shared storage: files kept in fixed-size chunks on several machines, reached over S3 and NFS. One Go binary, no other services. A sennit is braided cordage, which holds when one strand parts.

This is a proof of concept. What was checked, and how, is in [testing.md](testing.md). This file says how it is meant to work and why.

## What it promises

1. **A metadata write is acknowledged only once a majority of the configured masters has it on disk.** With 3 masters, one can be lost at any moment, in any way, without losing an acknowledged write.
2. **Metadata never refers to a chunk that isn't recorded on the bucket's number of disks, each on a different machine.**
3. **An old active master can't change anything.** Not because its lease ended or its clock says so, but because a majority has promised, on disk, to refuse it.
4. **When it can't keep those promises it stops accepting writes** rather than accept ones it may lose.

What can still be lost is listed under [What can be lost](#what-can-be-lost).

## The parts

| Role | Does | Keeps |
| --- | --- | --- |
| Master | Buckets, folders, files, S3 users, where chunks are, repair. One is active, the others follow | The log and the state, each in Badger |
| Chunk server | Stores chunks on one or more disks | One Badger database for each disk |
| S3 server | Serves S3. Any number | Nothing |
| NFS server | Serves NFSv3 and v4.0. Any number | Nothing |
| UI | The web pages and their API | Nothing |

One process can run any mix of roles. S3 and NFS servers ask the active master about files and move chunks to and from chunk servers directly, so file data never passes through a master.

Paul's `gossip` library is used by all of them to find each other, and its `leader` package, among the masters, chooses which one should be active.

## Why the leader alone isn't enough, and what makes it safe

`gossip/leader` (v0.32.1) gives a leader elected by a majority with a lease. From its source:

- The vote request has no field saying how recent the candidate's data is, so a stale master can win.
- Votes are kept in memory only. A restarted voter waits out a lease before voting, which prevents two leaders but not a stale one.
- The term after a full restart is taken from the clock.

So Sennit treats the leader as **advice: "you should try to be active"**. Nothing about safety depends on it. If it were wrong, or named two leaders at once, writes could stall but not be lost. The tests do exactly that: they appoint masters at random, several at a time.

What makes it safe is a log on the masters, `internal/mlog`:

### The log

Every change is a numbered entry. Each master keeps on disk:

- `promised`: the highest epoch it has agreed to follow. It refuses anything from a lower one.
- the entries, each with its index and the epoch it was written in.
- the state made by applying committed entries in order.

An epoch is `round × 64 + the master's position in the configured list`, so two masters never use the same one.

**Taking over.** When the leader package names a master, it:

1. picks an epoch above any it has seen, and saves its own promise of it;
2. asks all masters to promise it. Each saves the promise **before** answering, and answers with the epoch and index of its last entry;
3. needs promises from a majority, itself included;
4. finds the newest log among those answers: highest last epoch, then highest last index. If that isn't its own, it copies what it lacks from that master first;
5. adds an empty entry in its own epoch. Once a majority has that entry, everything before it is committed too, and only now is it active and answers requests.

Any acknowledged write is on a majority, two majorities always share a master, so step 4 always finds it.

**Writing.** The active master saves the entry and then sends it to the others. The order matters for recovery, below. When a majority has saved it, it is committed, applied, and the client gets its answer. An entry is accepted only if the one before it matches (same index and epoch), so logs can't have gaps or diverge unseen. Entries on a follower that conflict with the active master's are replaced in one transaction.

An entry from an earlier epoch is never counted as committed by its copies alone, only through a later entry in the current epoch (step 5). Without that rule an entry that a majority holds can still be replaced (Raft paper, figure 8).

**Reading.** An active master that has been cut off doesn't know it. Before answering a read it confirms with a majority that no higher epoch was promised. Reads arriving together share one check. No clocks are involved.

**Is this Raft?** The log rules are the same ideas as in Raft, Viewstamped Replication and Multi-Paxos, because they are the known way to get this property. What isn't there is Raft's own election: the gossip leader chooses who tries. Nothing was imported and gossip isn't changed.

### Masters that come back with old data

A majority only protects a write if masters don't forget what they acknowledged. One restored from an old copy of its disk, or given a new empty one, has forgotten. LeilFS's failure is close to this. So:

- Every second each master tells the others its `(promised, last epoch, last index)`. They save it: they are its *witnesses*.
- When it starts, it asks the others what they last heard. It takes part only after at least `majority - 1` of them answered, which it would need anyway.
- If a witness remembers more than it has, or its disk is empty, it is **recovering**: it doesn't promise, doesn't count towards a majority and can't be active. It needs an answer from **all** the other masters. The active master saves an entry before it asks anybody to acknowledge it, so whatever this one acknowledged and forgot is known to whoever asked. Then it takes the highest promise among the answers, and follows the active master until it has at least the newest log position among them.
- If another master turns out to be recovering too, everybody is asked again, and it goes on only if no more have forgotten than may fail (with 3 masters, one).
- When every other master answers with an empty log, no write was ever acknowledged, and it starts as a member of a new cluster.

A recovering master counts as a failed one. With 3 masters, a restored one plus another failure stops writes until that other one is back.

**The gap that remains.** Sennit notices old data only if a master it can reach remembers more. If one is restored from a copy while the only other master that saw its last writes is cut off, nobody can tell, and those writes can be lost. With 3 masters that is two failures at once. So **start a master restored from a backup with `-recover-master`**, which has it catch up whatever the others say.

If more masters lost their data than may fail, none can be trusted and the cluster stays stopped. `-trust-master-data` starts one all the same, and says that acknowledged writes may be lost.

### A fixed set of masters

The majority rule holds only while all agree on who the masters are. The list is in the configuration, and each master writes it down and refuses to start with another one. Masters also refuse each other's messages if their lists differ, order included. Changing the set isn't possible yet.

### If the chosen master can't work

If a master can't finish taking over, or can't commit, for 10 seconds, it withdraws from the election for a while so that another is chosen.

## Exactly once

A client that gets no answer can't know whether its write happened, and asks again, perhaps another master. Without care "create only if absent" would then fail on its own file.

Every S3, NFS and UI server opens a **session**, itself an entry in the log. Each request has the session and a number. The state keeps the answer to each until the client says it has it, so asking again returns the first answer. A session not renewed for a minute is ended, by an entry in the log, and requests from it are refused from then on. An old request turning up late can't be applied a second time.

## Files: real folders

The choice was between flat keys, as S3 has, and real folders, as NFS has. **Folders are real.** Each file, folder or link has a number (its inode), and a folder's entries map names to numbers.

- Renaming a folder of any size changes one entry, atomically, in one log entry. With flat keys every file below it would change.
- An NFS file handle is the file's number, so it survives a rename and means the same on every NFS server.
- S3 keys become paths: `a/b/c.txt` is `c.txt` in folder `b` in folder `a`.

The price is on the S3 side. These keys are refused: ones with an empty, `.` or `..` part, a part over 255 bytes, and `a` where `a/b` exists as well as the other way around. Folders made only to hold an S3 object are marked, and removed when their last entry is deleted over S3, so they don't linger as they would on a disk.

Folder entries are stored so that they sort as S3 wants (`a-b` before `a/`), so listing needs no sorting.

Renaming between buckets is refused on NFS (`EXDEV`), and `mv` then copies.

### Attributes

Each has uid, gid, mode, size, mtime, ctime, a version, S3 user metadata and content type. The version is the index of the log entry that last changed it, so it only goes up, and never repeats.

- **NFS:** all are real. New files belong to the user making them, as the client says (AUTH_SYS). The **server** checks permissions. A Linux client doesn't do it all by itself: tried without, any user could `chmod` another's file.
- **S3:** new files get the S3 user's uid and gid, and the bucket's default modes. `x-amz-meta-uid`, `-gid`, `-mode` and `-mtime`, the names `rclone` and `s3fs` use, set and show the real attributes.

### Chunks

Files are cut in pieces of a fixed size, 1 MiB unless chosen otherwise when the cluster is made. A chunk is named by the SHA-256 of its content, so equal chunks are stored once, in any bucket. Each piece of a file is its own record, so changing 4 KB of a 100 GB file writes one new chunk and one record. A missing record is a hole and reads as zeros.

Changing part of a chunk reads it, changes it, and stores the result as a new chunk. The master swaps the record only if it still names the chunk that was read. If another NFS server changed it meanwhile, the change is made again on the new content, so two servers writing different parts of one chunk both keep theirs.

Large files are built out of sight in batches and then given their name in one entry, so a half-written upload is never seen.

### Locks across NFS servers

NFSv4 byte-range locks are kept by the masters, in the log, by file number and session. All NFS servers see the same ones and they survive a failover. When an NFS server dies its session ends within a minute and its locks go. Writes from it are refused afterwards, so it can't write on under a lock it has lost. NFSv3 locks (NLM) aren't supported: mount with v4.0, or `nolock`.

## Chunks: placing, keeping, deleting

### Writing

1. The S3 or NFS server asks the active master about a batch of chunks. For each the answer is "already stored" or a list of chunk servers on different machines, plus a dated **ticket**.
2. It sends each chunk to all of them. Each stores it, and answers with a receipt: its disk, and a **stamp**, a random number for this one copy.
3. If one fails it asks for another. With fewer machines than the bucket's target the write **fails**.
4. It sends the metadata change with the receipts. In the log, in order with everything else, it is checked: enough copies on different machines, none being deleted, ticket not expired. Otherwise it is refused, and the chunk is uploaded again.

Chunks are never changed in place.

### Where chunk locations live

In the log, not only in the chunk servers' reports. A new active master then knows at once where everything is, and "are there enough copies left?" is decided in one order rather than from what one master believes. The cost is a log entry for each batch of repairs. Reports are used to correct it: when a chunk server starts it lists what it has. Copies it should have but doesn't are asked about again by stamp, then struck off and repaired. Ones nobody knows are leftovers.

A disk is known by a number written on it, so a replaced disk is a new one, and its old copies are missing. A chunk server remembers which disk was where. If it finds an empty folder instead, it doesn't use it, as most likely the disk isn't mounted. `-accept-new-disks` says it was replaced.

After every start of a chunk server its copies are compared with the records once. Until then they don't count as "already stored", as a power loss may have taken some. If a chunk is stored again on a machine that has it, the record takes the new copy and the old one is condemned, because only the new one is known to be there.

On a chunk server the disk follows from the chunk's hash, with a chance in proportion to free space, so the same chunk goes to the same disk.

### Repair

The active master goes through all chunks steadily, and at once through those affected when a server or disk goes.

- **Too few copies:** a server or disk missing for less than the wait (5 minutes by default) is left alone, as most come back. Then another machine is told to fetch a copy from one that has it, checks its hash, and the new copy is recorded.
- **Too many:** when a server returns after repair, or a target is lowered. The copies to be kept are **read and checked first**. Then the surplus one is condemned.
- **Damaged:** every read is checked against the chunk's name, by the reader. A damaged copy is reported, checked, replaced from a good one, and only then removed. If it is the last copy it is kept and reported.

A new master counts servers as missing only from when it took over, so a failover doesn't set off repairs.

Repair and scrubbing have limits on bytes per second and on how many run at once, and slow down further while clients are busy.

### Deleting

This is where deduplication is dangerous: a chunk nothing uses can be wanted again just as it is deleted. Nothing is deleted without first being **condemned** in the log.

1. Each chunk's record counts its uses, by bucket. The number of copies it needs is the highest target among buckets using it.
2. At zero uses it waits (24 hours by default). A new use in that time takes it back.
3. Then an entry condemns its copies, by stamp. When that entry is applied the uses are checked again: any use that came first in the log stops it. Any that comes later is refused and has to upload.
4. After another wait (1 hour) chunk servers delete the copies with exactly those stamps.

A chunk uploaded again gets a new stamp, even where the old copy is still there, so a delete order for the old stamp can't touch it.

Surplus copies go the same way, and the check when applied is that enough others remain that aren't condemned. Leftovers from abandoned uploads are condemned after 24 hours, far longer than a ticket lasts (1 hour), so an upload still on its way is never one.

Chunk servers also keep the highest epoch they have seen, and refuse orders from a lower one. That is a second barrier: an old master can't condemn anything to begin with.

Times come from the active master and are kept in the log, where they only go forward. A clock that jumps ahead expires tickets along with everything else, so uploads are retried rather than lost.

## S3 users: on the masters

Users and which buckets they may read or write are in the same log. The other choices were each S3 server's configuration, which has to be kept the same by hand and can't be changed at once, or gossip's `kv`, where a removed user could come back by a merge. Here creating a user with access to a bucket is one change, and it survives failover.

Secrets are stored encrypted (AES-256-GCM) with a key derived from the cluster key, so a copy of a master's disk doesn't reveal them, unless it has the cluster key too. S3 servers never get the secret: the master gives them the signing key for one user, one day and one region, which is all that checking a signature takes. They keep it for 30 seconds, so a removed user can go on for that long.

## Between the parts

All use mutual TLS 1.3. The certificate's key is derived from the **cluster key**, one 32-byte secret in each machine's configuration, and each side accepts only that key. This proves both ends belong to the cluster and encrypts what they say. Gossip is encrypted with another key derived from the same secret. Anyone with the cluster key can do anything.

NFS clients aren't authenticated. NFS servers accept only listed addresses, loopback by default, and believe the uid a client gives.

## Would CRDTs do for the file metadata?

Paul's question. A CRDT is data that several machines change without asking each other, and that always merges to the same result.

**For uid, gid, mode and S3 metadata: mostly yes.** Keep each with its own timestamp, newest wins, and a `chmod` on one master and a `chown` on another both survive, with no leader to wait for. That is a real gain, with limits: of two `chmod`s at once one is dropped silently, "newest" is only as good as the clocks, and `chown` clearing the setuid bit ties two attributes together. Size and mtime don't stand alone either, as they follow from the content.

**For the rest, merging gives *an* answer but not the *right* one:**

| Needed | What goes wrong when both sides of a split accept it and merge later |
| --- | --- |
| Create only if absent (`O_EXCL`, `If-None-Match`) | Both clients are told they made it. Lock files and `git` depend on only one being told so |
| Write only if unchanged (`If-Match`) | Both succeed, and one's write is discarded after it was told yes |
| Unique names in a folder | Two different files with one name. One must be renamed or hidden |
| Moving folders | `a` into `b` here and `b` into `a` there make a loop. Known CRDTs for this undo one of the moves, after it was acknowledged |
| Deleting unused chunks | "Nothing uses it" is never certain while an unseen master may have just used it. So never delete, or wait for every master, including the dead one |
| Quotas and enough copies | Each side stays within the limit and the total doesn't |

**And merging doesn't protect an acknowledged write.** If one master accepts it and is lost before passing it on, there is nothing to merge. Avoiding that needs a majority to have it before the answer, and once each write waits for a majority the CRDT's gain, writing without the others, is gone. What remains is its cost: keeping markers for deleted things until everyone has seen them.

They would earn their place if each half of a split had to go on accepting writes, such as between two sites. That isn't wanted here: it is one LAN, and stopping is better than losing.

**So file metadata is in the log, all of it.** Splitting it, with uid and mode as CRDTs and the rest in the log, would add a second set of rules for no gain. Merging data is still used where it fits: gossip's membership, which only says who is around.

## Syncing to disk

Paul said "probably don't need sync", but wanted it as an option. Sennit reads that as **fsync**, making the disk store a write before it is acknowledged, not as syncing buckets or files between places.

There are two settings, because the risks differ:

| Setting | Default | Why |
| --- | --- | --- |
| `meta_sync` | **on** | Small writes, many share one sync. Off, a master that loses power can forget what it acknowledged, and the majority rule relies on it not doing so. It covers the log and the state |
| `chunk_sync` | **off** | As Paul asked. Another machine has a copy, and a missing one is noticed at restart and repaired |

With sync off, data is still safe when a *process* is killed or crashes: it is already with the operating system. Only power loss or a kernel crash matters.

## What can be lost

| Event | `chunk_sync` off (default) | `chunk_sync` on |
| --- | --- | --- |
| One machine lost, any kind | Nothing | Nothing |
| As many machines as copies lost for good at once | Chunks that were only on those | The same |
| All machines lose power together | File data of about the last 30 seconds may be damaged: names and sizes are there, content isn't. It is found and reported, not hidden | Nothing, if the disks are honest about fsync |
| The same with `meta_sync` off | Also recent changes to names and attributes, and in bad cases older ones | |

The SSDs intended for this have no power-loss protection. They should honour fsync, but slowly, and Sennit can't check that they do.

Also lost by design: NFS writes the client hasn't been told are saved. The client keeps them and sends them again, as with any NFS server.

## Badger

Used for the log, the state, and chunks. For chunks its value log keeps large values outside the sorted tree. [benchmarks.md](benchmarks.md) compares it with plain files plus a Badger index (`kind = "files"`), which did clearly better. Badger stays the default, as Paul asked.

Two things about Badger 4.9.6 had to be worked around everywhere: killed at the wrong moment it leaves an empty file and never opens again, and on a full disk it takes the process down. Sennit removes such files, and stops writing before the disk is full.

## Not in this proof of concept

- Changing the set of masters while running. It is fixed in the configuration.
- Quotas, versioned objects, lifecycle rules, S3 ACLs and policies beyond read or write for each bucket.
- NFS with Kerberos. A client's word is taken for who its users are.
- NFS locks being reclaimed after a server restarts. They are lost, and the client is told.
- Hard links and extended attributes. Zones: it is for one LAN.
- The `knot` plugin.
