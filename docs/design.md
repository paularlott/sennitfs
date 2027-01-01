# SennitFS: design

SennitFS is LAN shared storage: files kept in fixed-size chunks on several machines, reached over S3, NFS, or a mount of its own on Linux. One Go binary, no other services. A sennit is braided cordage, which holds when one strand parts.

This is a proof of concept. What was checked, and how, is in [testing.md](testing.md). This file says how it is meant to work and why.

## What it promises

1. **A metadata write is acknowledged only once a majority of the configured masters has it.** With 3 masters, one can be lost at any moment, in any way, without losing an acknowledged write. By default "has it" means in memory, and on disk within about a second: see [Writing to disk](#writing-to-disk).
2. **Metadata never refers to a chunk that isn't recorded on the bucket's number of disks, each on a different machine.**
3. **An old active master can't change anything.** Not because its lease ended or its clock says so, but because a majority has promised, on disk, to refuse it.
4. **When it can't keep those promises it stops accepting writes** rather than accept ones it may lose.

What can still be lost is in the table under [Writing to disk](#writing-to-disk).

## The parts

| Role | Does | Keeps |
| --- | --- | --- |
| Master | Buckets, folders, files, S3 users, where chunks are, repair. One is active, the others follow | The log, in files of its own, and the state, in Pebble |
| Chunk server | Stores chunks on one or more disks | Large files that chunks are added to, and an index of them, on each disk |
| S3 server | Serves S3. Any number | Nothing |
| NFS server | Serves NFSv3 and v4.0. Any number | Nothing |
| Mount | `sennit mount`: the files on a Linux machine through FUSE, without NFS between | Nothing |
| UI | The web pages and their API | Nothing |

One process can run any mix of roles; a mount is a process of its own. S3 and NFS servers and mounts, called gateways below, ask the active master about files and move chunks to and from chunk servers directly, so file data never passes through a master.

The `gossip` library is used by all of them to find each other, and its `leader` package, among the masters, chooses which one should be active.

## Why the leader alone isn't enough, and what makes it safe

`gossip/leader` (v0.34.0) gives a leader elected by a majority with a lease. From its source:

- The vote request has no field saying how recent the candidate's data is, so a stale master can win.
- Votes are kept in memory only. A restarted voter waits out a lease before voting, which prevents two leaders but not a stale one.
- The term after a full restart is taken from the clock.

So SennitFS treats the leader as **advice: "you should try to be active"**. Nothing about safety depends on it. If it were wrong, or named two leaders at once, writes could stall but not be lost. The tests do exactly that: they appoint masters at random, several at a time.

What makes it safe is a log on the masters, `internal/mlog`:

### The log

Every change is a numbered entry. Each master keeps:

- `promised`: the highest epoch it has agreed to follow. It refuses anything from a lower one. This is always flushed to disk before it is used.
- the entries, each with its index and the epoch it was written in.
- the state made by applying committed entries in order.

An epoch is `round × 65536 + the master's number`, so two masters never use the same one. The numbers are [below](#adding-and-removing-masters).

**Taking over.** When the leader package names a master, it:

1. picks an epoch above any it has seen, and saves its own promise of it;
2. asks all masters to promise it. Each saves the promise **before** answering, and answers with the epoch and index of its last entry;
3. needs promises from a majority, itself included;
4. finds the newest log among those answers: highest last epoch, then highest last index. If that isn't its own, it copies what it lacks from that master first;
5. adds an empty entry in its own epoch. Once a majority has that entry, everything before it is committed too, and only now is it active and answers requests, after waiting until all leases an earlier one gave are over ([below](#keeping-metadata-in-memory)).

Any acknowledged write is on a majority, two majorities always share a master, so step 4 always finds it.

**Writing.** The active master writes the entry to its log and then sends it to the others. The order matters for recovery, below. When a majority has saved it, it is committed, applied, and the client gets its answer. An entry is accepted only if the one before it matches (same index and epoch), so logs can't have gaps or diverge unseen. Entries on a follower that conflict with the active master's are replaced in one transaction.

**The active master works on a change while the others are being sent it.** It works out what the change does, and keeps that to itself: nobody can read it, and nobody is told. Once a majority has the entry, it only has to be taken in. If another entry gets its place in the end, what was worked out is thrown away. So who waits for a change waits for the network or for the work, whichever takes longer, and no longer for both. The order of changes and the rule for when one counts are as before.

**The records that nearly every change needs** (the session, the bucket, the last files and folders used, the list of servers) are also kept in memory by each master, at most some 16 MB. Changes go through one place only, which keeps these up to date, so they are never older than the state on disk.

An entry from an earlier epoch is never counted as committed by its copies alone, only through a later entry in the current epoch (step 5). Without that rule an entry that a majority holds can still be replaced (Raft paper, figure 8).

**Reading.** An active master that has been cut off doesn't know it. Before answering a read it confirms with a majority that no higher epoch was promised. Reads arriving together share one check. No clocks are involved.

**Is this Raft?** The log rules are the same ideas as in Raft, Viewstamped Replication and Multi-Paxos, because they are the known way to get this property. What isn't there is Raft's own election: the gossip leader chooses who tries. Nothing was imported and gossip isn't changed.

The others learn that an entry is committed with the next one, or by themselves after 3 ms. Sent at once, that would hold up an entry that comes just after it, as each master is sent one thing at a time.

### Masters that come back with old data

A majority only protects a write if masters don't forget what they acknowledged. One restored from an old copy of its disk, or given a new empty one, has forgotten. LeilFS's failure is close to this. So:

- Every second each master tells the others its `(promised, last epoch, last index)`. They save it: they are its *witnesses*.
- When it starts, it asks the others what they last heard. It takes part only after enough of them answered for a majority, which it would need anyway.
- If a witness remembers more than it has, or its disk is empty, it is **recovering**: it doesn't promise, doesn't count towards a majority and can't be active. It needs an answer from **all** the other masters. The active master saves an entry before it asks anybody to acknowledge it, so whatever this one acknowledged and forgot is known to whoever asked. Then it takes the highest promise among the answers, and follows the active master until it has at least the newest log position among them.
- If another master turns out to be recovering too, everybody is asked again, and it goes on only if no more have forgotten than may fail (with 3 masters, one).
- **After a power cut** a master may lack the last second of its log, and knows it, as it wasn't stopped properly and the machine has been restarted. It recovers in the same way, but as its promises are all there it doesn't count against that limit. So a cluster whose machines all lost power starts by itself once **every** master is back, with the newest log any of them has. If one never comes back, `--trust-master-data` starts it without.
- When every other master answers with an empty log, no write was ever acknowledged, and it starts as a member of a new cluster.
- What only it had is gone with its disk, and was never acknowledged. The others remember it a little longer, so it notes how far that went. If it is restarted just then, it isn't taken for old data once more: that would count as a second master that has forgotten.
- **What it copies can be of a later epoch than it has promised**, if another master took over meanwhile. It then promises that one as well. Otherwise the master before could still send it something, which contradicts what it has, and it would stop.
- It copies what it lacks from the master with the newest log, whether that is active or not: of two masters neither can be active without the other, and gossip elects nobody until a majority is ready.

A recovering master counts as a failed one. With 3 masters, a restored one plus another failure stops writes until that other one is back.

**The gap that remains.** SennitFS notices old data only if a master it can reach remembers more. If one is restored from a copy while the only other master that saw its last writes is cut off, nobody can tell, and those writes can be lost. With 3 masters that is two failures at once. So **start a master restored from a backup with `--recover-master`**, which has it catch up whatever the others say.

If more masters lost their data than may fail, none can be trusted and the cluster stays stopped. `--trust-master-data` starts one all the same, and says that acknowledged writes may be lost.

**One of the first masters that never got an entry counts as one that forgot**, if the masters were changed before it was reached again. It can't tell that from having lost its disk. So if another one does lose its disk just then, that can be one too many. The cluster stops then, with nothing lost, although it would be safe to go on.

### All masters lost: starting again from a copy

`sennit master backup` stores a consistent copy of the state (a snapshot, compressed, with a checksum made with the cluster key), taken from a master that follows. Nothing makes one by itself. Copies on chunk servers are plain files next to the packs, in `masters/`, that no record mentions.

A copy is old, and chunk servers, gateways and old masters may remember more than it does. All that they agreed on after it has to mean nothing any more. So `sennit master rescue` begins **another cluster** with the same content:

- **It has one master**, with the name and address in its configuration. Who the masters were is in the copy, but not which of them come back. The others are added like any new master, and until then there is one copy of the metadata, which `status` says.
- **The name of a cluster says when it was rescued**: it begins with the epoch the new log starts at, 0 for one that never was. It is part of the set of masters, and sent with each message between them. A master of an earlier one stops for good when it meets a later one. Two that were rescued from the same copy leave each other alone. The gap: if a majority of old masters starts where it can't reach the new one, it goes on by itself.
- **All numbers jump** beyond what the old masters can have given out: epochs, log positions, and those of files, buckets and sessions.
- **Sessions, locks, and uploads allowed before the rescue** don't count.
- **No chunk server counts as compared with the records**, even one that went on running, until all its chunks were. Before that, an upload could rely on a chunk that was deleted after the copy.
- **Chunks nobody knows are kept** for `rescue_wait`, 30 days, if they were stored before the rescue or in the hour after. What the copy had as unused is forgotten, and so kept as well.

Versions of files go back to what they were in the copy. A gateway or mount that ran on may prefer the newer one it remembers, so these have to be restarted.

**Why not from the chunk servers alone?** Chunks don't say which file they are of. Writing that with each would cost every small write, for something that should never happen.

### Adding and removing masters

A majority only means something while it is clear of whom. So the set of masters is itself an **entry in the log**, with name, address and number of each, and it changes as in Raft's change of a single server:

- **An entry with another set counts from when it is in a master's log**, committed or not. Sets are flushed to the disk at once.
- **One master at a time is added or removed**, and only by an active master that has committed an entry of its own epoch, when no other change is open.
- **Until that entry is committed it takes a majority of both sets**, the old and the new. For Raft the new one is enough, as its servers never forget. Ours may lose a disk and then ask the others, and those may only know the old set. With both majorities, whatever they go by, someone who knows better is among them.
- **Of several sets that aren't known to be committed only the last counts.** It was proposed after the active master had an entry of its own epoch committed, and the set before it. So an earlier one is either in that same log and followed by this one, or can't be committed any more. It may still be in the old log of a machine that is no longer a master. This isn't so for the set that the log begins with, as nothing is committed before that: there all count.
- **A master that is being removed is only given another number, to be added again, once a majority knows of the removal.** Until then it may take its vote, which it can't give by another number.
- **Before proposing it, the active master asks majorities of both sets if they are there.** An entry that can't be committed would stop all writes, and can't be taken back.
- **A new master catches up first**, without a vote, until it is less than 1,000 entries behind. The request to do so names a random number that it makes up at each start, so that a late message can't make a master of one whose disk was replaced meanwhile. It isn't kept on the disk, as an old copy of that would have it too.
- **One can only be active if it is in every set that counts.** A master that was just added might not be known yet to one that has to ask everybody.
- **The active master isn't removed by itself.** It asks the one with the longest log to take over, and that one removes it. If the last one were to go, it is refused.
- **A change is done when a majority knows it**, not only the active master: one more entry is committed after it. Else that one could lose its disk, and the others would go on needing a master that was removed and is gone. So keep a removed master's disk until `master remove` says it is done.
- **An active master looks at the set again after copying a newer log**, as the masters may be others by then.

**Numbers.** An epoch is `round × 65536 + the master's number`. Each gets the next number when it is added, and none is given twice, also not to a machine that comes back under the same name. So epochs, witnesses and acknowledgements of the one before are never taken for the new one's. A number that was offered to a master that then wasn't added can be offered to another one, so name and number are always compared together.

**What the other rules mean when sets differ:**

| Rule | With sets that change |
|---|---|
| Witnesses | Are kept by number. A master that starts goes by all sets that count, and needs majorities of each |
| All other masters have to answer a recovering one | All others in the newest set that *any* of them knows to be committed, and in each later one that may have been. Whoever asked this master to acknowledge something was active, and so in one of these |
| Sets that were undone | Each says how far it knows the log to be committed. A set before that which isn't the committed one was undone, and is left out. So is one in whose place, or after it, a log has entries of a later epoch without having the set: who was active then had all that was committed |
| Fewer than a majority may have forgotten | In each of those sets |
| Power cuts | Sets are flushed, so an acknowledged change isn't lost with the last second. What was known to be committed is noted as well: the masters before may be gone |
| `--trust-master-data` | Takes the newest set this master has. It doesn't make a new majority: with two of three gone for good that master still can't be active. Make a copy of its metadata and use `sennit master rescue` |

**A removed master** finds out from the others, or from the log, and then waits to be added. It gets no promise from any who know, so it can't disturb. If it is added again it has a new number and catches up like a new one.

**Who a master is to talk to** at first is in its configuration, and after that in its log. If its data is gone and its configuration is old, it asks those, and learns from them who the others are. If the set says it is one of them, it recovers; if not, it waits to be added. Its own list counts only if nobody knows of a set. A new cluster is only begun when all in the list answer, have the same list, and have nothing.

**What is refused, or can't be done:**

- With two masters, one of them dead: nothing can be written, and so the dead one can't be removed either. Start it, or rescue the cluster from a copy of the other's metadata. Two masters are no safer than one, only a step to three.
- Moving a master to another address by editing files. `sennit master add NAME=NEW` tells the others. One that moved is found if it can reach the others itself; if several move at once, do one after the other.
- **A copy of a master's disk from when it was the only one** believes it still is, as its majority is itself. It first listens for two seconds for others that know better, but if they can't reach it, nobody tells it. Start such a copy with `--recover-master`.
- **A master that was there when the cluster began, and was away ever since,** has nothing, and neither has one that lost its disk and was started with the list from back then. If masters were added meanwhile the two can't be told apart, so it counts as one that has forgotten, and recovers. That only matters if another loses its disk before it has. When it is merely restarted before the first change, it has lost nothing and goes on.
- After all machines lost power, one that was catching up can have more of the log than any master. It stops, and has to begin with an empty folder.

**How everybody else learns of it.** Any master says who the masters are, active or not. Chunk servers, gateways and mounts ask those they know every 5 seconds, and when one doesn't answer as it should. Those with a data folder keep the answer in `masters.json`. They only listen to their own cluster, or one rescued from it. The leader package is told how many there are, and to forget those that are gone.

**The active master stays when others are added**, whoever the leader package then chooses: a chosen one takes over only when it hasn't heard from an active one for a second.

### One master

One master is a majority of itself, and one chunk server can have buckets with one copy, so a cluster can begin on one machine and grow. That isn't treated as a fault: `sennit status` and the web UI say what there is only one of. A bucket made without a number of copies gets two, or one while the chunk servers are all on one machine. Raising it later is `sennit bucket set`, and repair makes them.

### If the chosen master can't work

If a master can't finish taking over, or can't commit, for 10 seconds, it withdraws from the election for a while so that another is chosen.

**A full disk** isn't a failure of the master. It votes and leads no more until there is room, and another one does. Each says in its answers how much room it has, and the active one takes no command that makes the metadata larger once a majority has less than 256 MiB. The rest, such as deleting, giving locks back, sessions and saving files' journals, goes on with what is left. If even that is used up nothing is acknowledged, and all goes on once there is room. A file `reserve` (32 MiB) is kept for this as on chunk servers.

## Exactly once

A client that gets no answer can't know whether its write happened, and asks again, perhaps another master. Without care "create only if absent" would then fail on its own file.

Every S3, NFS and UI server opens a **session**, itself an entry in the log. Each request has the session and a number. The state keeps the answer to each until the client says it has it, so asking again returns the first answer. A session not renewed for a minute is ended, by an entry in the log, and requests from it are refused from then on. An old request turning up late can't be applied a second time.

While a request has no answer yet, those to all later ones are kept as well. At most 100,000 are, for each session: a client waits when that many came after one that is still open, and the masters refuse what goes beyond. So no answer that is still needed is ever dropped.

## Files: real folders

The choice was between flat keys, as S3 has, and real folders, as NFS has. **Folders are real.** Each file, folder or link has a number (its inode), and a folder's entries map names to numbers.

- Renaming a folder of any size changes one entry, atomically, in one log entry. With flat keys every file below it would change.
- An NFS file handle is the file's number, so it survives a rename and means the same on every NFS server.
- S3 keys become paths: `a/b/c.txt` is `c.txt` in folder `b` in folder `a`.

The price is on the S3 side. These keys are refused: ones with an empty, `.` or `..` part, a part over 255 bytes, and `a` where `a/b` exists as well as the other way around. Folders made only to hold an S3 object are marked, and removed when their last entry is deleted over S3, so they don't linger as they would on a disk.

Folder entries are stored so that they sort as S3 wants (`a-b` before `a/`), so listing needs no sorting.

Renaming between buckets is refused on NFS (`EXDEV`), and `mv` then copies.

### Names

Names are **case sensitive** and kept as they were given: `Photo.jpg` and `photo.jpg` are two files, through a mount, NFS and S3 alike. They are compared byte for byte, so two ways of writing the same accented letter in Unicode are two names as well. A name has 1 to 255 bytes, without `/` and the zero byte. Any other byte will do, but S3 takes only UTF-8.

macOS and Windows usually ignore case on their own disks. A project with names that differ only in case is fine here, and loses files when it is copied there.

### Several names, and special files

**A file can have several names** (hard links), in any folders of its bucket. Its inode has one of them, as each has, and a count of the others. The others are records under the file's number, so a file with very many names costs no more to change. When the name in the inode goes, the first of the others takes its place. The file goes with its last name, and until then it counts once for the bucket's size.

- S3 lists each name as an object with all of the content. Putting an object at one name replaces that name, and the others keep what they had.
- `sennit clone` makes a file of its own for each name, as `rsync -a` does. They share the chunks.
- What a client remembers of a file is forgotten by its number, whatever name it was found by. A mount never replaces a file with several names in its own memory, only in the cluster: others would find it by another name, or by number, without asking the mount.

**Pipes, sockets and device nodes** are kept with their numbers for the machines that mount them. S3 doesn't show them. Devices are for root only, also in `sennit clone`, and the mount is `nodev`.

A folder's link count is 1, as in btrfs, which says that the folders in it aren't counted.

### Old versions and locks

A bucket can keep what S3 replaces and deletes. **The present version is an ordinary file in its folder, and older ones are outside the tree**, in records of their own by bucket, path and position, the newest first. So listings, mounts, snapshots, clones and `sennit send` neither see them nor pay for them, and a bucket that doesn't use it pays one look at a field that was read anyway. The other way, all versions in the folder, would have had each of those skip them.

- **An older version keeps its inode and its pieces**, which go on counting as uses of their chunks. Nothing is copied. Deleted, it goes the way of any removed file, and frees what nobody else uses.
- **A position is the log's time in nanoseconds**, or one more than the last if that is later. So ids only go up, and every master gives the same. A **delete marker** is a record without a file. When the newest marker or version is deleted, the next one gets its place in the folder back.
- **An id always means the same content.** A file loses its own when a mount changes it, and is then what S3 calls `null`. What mounts do is never kept: a version for each write would be of no use.
- **A lock is in the inode**, and the state itself refuses, in the few places where any change of content and any removal ends up. No gateway is trusted with it. In a bucket with locks a folder that has something in it can't be renamed, as that would take what is locked away from its key without looking at each.
- **Whether a lock is over** is decided by the time in the log entry, which never goes back, and so the same on all masters.

### Lifecycle rules

A bucket's rules are a record of their own, and the active master goes through each such bucket once a day. **What it puts in the log is what to look at, and not what to delete.** Whether something is due is decided when the entry is applied, by the rules, files, locks and time that there are then, so it can't delete what was changed in between, and doing it twice does nothing. A mount that holds the folder in memory hands it over first, as for anybody else's change. An entry has at most 100, so nobody waits long. That a day is done is noted with the rules; what a new active master does again finds nothing.

### Attributes

Each has uid, gid, mode, size, mtime, ctime, a version, S3 user metadata and content type. The version is the index of the log entry that last changed it, so it only goes up, and never repeats. The time of the last access is what somebody set, or else that of the last change: reading doesn't change it.

- **NFS:** all are real. New files belong to the user making them, as the client says (AUTH_SYS). The **server** checks permissions. A Linux client doesn't do it all by itself: tried without, any user could `chmod` another's file.
- **S3:** new files belong to the owner of the folder they are put in, or in a bucket with POSIX permissions to the user, whom the masters then check by owner, group and mode in the same step as the change, and get the bucket's default modes. `x-amz-meta-uid`, `-gid`, `-mode` and `-mtime`, the names `rclone` and `s3fs` use, set and show the real attributes.

### Chunks

Files are cut in pieces of a fixed size, 1 MiB unless chosen otherwise when the cluster is made, or for a bucket when that is made (`--chunk-size`). It is recorded with each file and never changes. A chunk is named by the SHA-256 of its content, so equal chunks are stored once, in any bucket. Each piece of a file is its own record, so changing part of a 100 GB file touches one record. A missing record is a hole and reads as zeros.

Changing a larger part of a chunk reads it, changes it, and stores the result as a new chunk. The master swaps the record only if it still names the chunk that was read. If another NFS server changed it meanwhile, the change is made again on the new content, so two servers writing different parts of one chunk both keep theirs.

**A small change is stored on its own, as a layer.** A database changes a few KB at a time and waits until each change is safe. Storing the whole chunk again for that sent and wrote 1 MiB for each copy. So a change of up to an eighth of a piece, where the piece is over 32 KiB, is stored as a small chunk, and the piece's record says "from here on, so many bytes are in that chunk". Several changes saved together share one of up to 64 KiB.

- Everything that holds for chunks holds for these: copies on other machines before the change is acknowledged, checksums, repair, clearing away.
- **Nothing is read or compared for it.** Changes go on top in the order of the log, so two machines changing the same piece don't get in each other's way, and the later change of a byte wins, as on a disk.
- Reading gets only the chunks that show in the part that is read.
- **Layers are folded into one chunk again** by the client that writes them: at once when a piece has 64, or they hold more than a whole piece, and otherwise when it has 8 or more and wasn't changed for 5 seconds. Changes made meanwhile stay on top, so nobody waits. The master does it only if nothing below the layers was replaced since they were read. A piece can have 256 at most; then writing waits for the fold.
- If the client dies before that, the layers stay until the piece is next written. That costs some speed in reading it, and no more.
- A chunk that several layers share is kept until the last of them is gone, so files changed at random take somewhat more room than their size.

**`sennit clone` of a whole folder is one entry in the log**, however much is in it, when root or a key asks, the destination is empty and in the same bucket, and nothing is excluded or shown one by one (`--exclude`, `--dry-run`, `-v`). The masters only note that the new folder is like the other. What is in it is made after that:

- **To everybody it is as if all was copied at that moment.** Whoever looks into such a folder first has it filled, a folder at a time, which the active master does before it answers. Whoever changes something in the source, or anywhere below it, first has the copies of that folder filled, so later changes never get into the copy.
- **The active master fills the rest by itself**, up to 200 files an entry, going on where it was after a failover. `sennit status` shows how many folders are left.
- Mounts that hold folders in the source hand over what they made there before it is noted.
- A copy of a folder that is still being filled works too, and so does deleting either of them.
- Until it is filled, the counts of files and bytes in the bucket are too low.

Mistakes in this would mix up versions silently, so it is tested against a model: see [testing.md](testing.md).

**In all other cases it goes through the folders, with entries for metadata only.** One entry makes up to 200 files that name the same chunks, and up to eight such changes are asked for at a time. The master counts how many files use a chunk, so the original can be changed or deleted without harm to the copy. Each file is copied as it is when the entry is applied, never half changed. Before that, a mount that holds one of the folders hands over what it made there. Files of more than 1,000 chunks are built like other large ones. If the other bucket asks for more copies than a chunk has, or cuts its files in another size, the content is read and stored again.

**Through a mount, the mount does it, for whoever asks**, as an ordinary user has no cluster key. They ask by `ioctl` on folders they have open, so the kernel says who they are and has checked that they can get there, also from a container. To show that a folder isn't mounted read-only for them, they first make a file in it. The mount then checks the mode of every file and folder as the kernel would, by the user, groups and capabilities of the process. It first saves all that was written through it, as some of that isn't in the cluster yet.

- **What it checked still has to hold when it is done.** For users other than root, each request to the masters says which owner, group and mode the folder had, which version the file and which file is to go. The master refuses it if that is no longer so.
- **Other mounts inside the folders** are looked up in the caller's list of mounts, and the copy is refused if there are any that aren't excluded: the mount itself knows nothing of them. It is also refused if the mounts that the two folders are on aren't in that list, as after a `chroot` elsewhere with the folder still open: the ones inside would then be missing too.
- **Nobody can hold it up.** A copy never waits for its output to be read. A user has at most two going on and eight open, all users together four, and root has four of its own. Paths longer than 4,096 bytes and, for users, folders of over a million files are refused. A copy ends when the program that asked does.
- **Not looked at:** rules of SELinux or AppArmor about single files below the folder. POSIX ACLs don't exist here.

Large files are built out of sight in batches and then given their name in one entry, so a half-written upload is never seen. A batch has up to 16 chunks. All uploads through one process share 128 MiB for what isn't stored yet, beside a chunk or two for each upload. When that is used up, an upload sends one small batch at a time, and none waits for another.

### Locks across NFS servers

Byte-range locks, of NFSv4 and mounts, are kept by the masters, in the log, by file number and session. All NFS servers and mounts see the same ones and they survive a failover. Who waits for one asks again after 2 ms, then less often, up to every 0.1 s, so it isn't first come, first served. When an NFS server dies its session ends within a minute and its locks go. Writes from it are refused afterwards, so it can't write on under a lock it has lost. NFSv3 locks (NLM) aren't supported: mount with v4.0, or `nolock`. Who may neither read nor write a file, nor owns it, can't lock it over NFS.

**A mount keeps the locks of a file it uses often.** SQLite takes about six locks for each change, and each was two round trips. So from the second lock of a file within 2 s on, a mount asks to keep that file's locks. The masters grant it when no other session has any, and note only that, in the log. From then on the mount gives them out by itself.

- When another client wants a lock there, or asks who has one, the master has the mount give them back first. The mount saves what was written to the file, tells the masters which locks are taken, and asks for each again for the next 5 s.
- **It gives out none without a lease** (the one of a second that names and attributes need, below), nor before it has asked a new master whether it still keeps them.
- They are its session's, as locks always were. When the session ends, who wants a lock on such a file waits until that one mount knows, or has no lease any more. Writes under a lost lock are refused as before.
- If the answer to its request is lost, it asks again before it says anything about that file's locks.
- **What it costs:** if the mount dies, others wait until its session ends (up to a minute) for a lock on a file it kept, even if none was taken there. Nobody else knows whether one was.

They are given back when none was taken for `--keep-locks` (10 s, or `SENNIT_MOUNT_KEEP_LOCKS`). With 0 the masters give each lock. NFS servers don't keep any.

In NFSv4 a client can also open a file and deny others to read or write it (share reservations). **Such an open is refused** (`NFS4ERR_NOTSUPP`): one NFS server can't keep the others to it, and there is no way to give the file and say so. The clients of Linux and macOS don't ask for it, Windows' would.

## Keeping metadata in memory

Asking the master for every name and attribute made small files slow. So gateways keep them in memory, for as long as they are in contact with the active master. **No master ever waits for a gateway to hear of a change:** with a thousand of them, each change would take as long as the slowest.

- A gateway has a **lease** of a second from the active master, renewed all the time.
- The master tells it of every change that others make, and goes on. A change is acknowledged once a majority of masters has it. So **for a moment another gateway can still show what was there before**: as long as a message takes, on a quiet cluster. Who made the change sees it at once.
- With many gateways each is told of several changes together, at most every 0.1 ms for each gateway there is, and never less often than every 0.1 s: with 100 gateways every 10 ms. So telling up to a thousand takes the master 10,000 answers a second at most.
- **It is for the gateway to see that it is still told.** Without a lease it uses nothing from memory. That is a second after the last answer it got, so also when a cable was pulled and nothing says so.
- **Where that moment would do harm, the answer has the news itself**: everything the gateway hasn't said that it heard. That is so when it gets a lock, when it may hold a folder (below), and when a change was refused, as it may have gone by something old. So whoever gets a lock sees all that was written under it before.
- **Changes are checked by the masters**, not against what a gateway remembers. Two that make the same name have one winner, and content is replaced only where it still is what the writer saw.
- For a gateway that is more than 100,000 keys behind, the list of what it hasn't heard is replaced by one word: forget everything.
- A new active master answers nobody until all leases given before are over (1.1 s), as a gateway may hold folders and give out locks under one. That is a fixed time, and not a wait for anybody.

**Two things only one gateway has,** and whoever wants them waits for that one, for as long as its lease lasts (1.1 s) and no longer: files it made in a folder it holds and hasn't saved yet, and the locks of a file that it keeps. Nobody else waits.

Some more about it:

- After a new master took over, a gateway has another number there. A change that is on its way is sent again with the new one. Under the old one the master would take it for somebody else's, and ask the gateway to give up the very folder it is saving to.

What is kept is by when it was used last, and by about how much memory it takes:

- Up to `meta_cache_min_mb` (256) everything stays, however old.
- Between that and `meta_cache_max_mb` (512), what wasn't used for `meta_cache_age` (30 minutes) is dropped, the oldest first. So what a backup went through is soon gone.
- There is never more than the most: what wasn't used for the longest time makes room.

They are in the `[nfs]` section, and `--meta-cache-min-mb` and so on for a mount.

So a gateway that hangs holds up nobody, and after a second it uses nothing from memory.

**What not waiting is worth.** Three masters on one machine, and clients with a folder in memory where another changes files ([`test/clients`](../test/clients/main.go)):

| Clients | Changes a second, one at a time (higher is better) | before, when masters waited for all | All have heard after (lower is better) | before |
|---|---|---|---|---|
| 16 | 7,216 | 1,957 | 1.3 ms | 1.4 ms |
| 100 | 7,106 | 485 | 2.4 ms | 3.6 ms |
| 1,000 | 5,216 | 53 | 41 ms | 16 ms |

With one of 16 clients hanging the longest change took 9 ms, and 1.1 s before.

**The kernel of a machine with a mount** keeps names and attributes too, and then the mount isn't even asked. In a virtual machine, an `rsync` of 60,000 files in 2,400 folders with nothing to copy took 0.15 s that way and 1.5 s without. With 123,000 files in 19,000 folders it was 2.0 s and 6.0 s: what is left is mostly folders' names.

- It may keep a file's for 10 minutes, but only what the mount has in memory as well. So the mount knows what to have it forget: what another machine changed, a few ms later; a folder that another mount takes; what has no room in memory any more; and **everything once contact with the masters is lost**.
- It keeps what a folder lists as well, and uses that again while the folder's version is the one it had when the list was begun.
- It is told of a name twice, a second apart, as an answer that was on its way the first time could bring the old one back.
- After a lock was given by the masters, the kernel has been told all there was to tell before the program goes on.
- That a name isn't there it believes for a second only, and so what folders are called. To have it forget a folder's name would take it away from programs that are in there.
- If the mount's process hangs, nothing can tell the kernel, and files can look as they were for up to those 10 minutes. Opening one waits for the mount.

**Where small files' content is** is remembered as well, and belongs to one version of a file: when that changes it isn't used any more. From the second file on that is read in a folder, the client asks about up to 16 others there in the same request.

**Content** is kept by its hash (128 MB, `--content-cache-mb`, or `content_cache_mb` in `[s3]` and `[nfs]`), so it can't be out of date: changed content has another hash. What wasn't used for 30 minutes is dropped. The kernel's own cache of a mount is dropped for files that another machine changed. How chunks are read is [below](#reading).

## The mount

`sennit mount` talks to masters and chunk servers directly. The kernel checks permissions. `flock` and `fcntl` locks work between machines.

**Making many small files** is what it is best at. A mount that fills a folder **holds** it: nobody else has anything of it in memory then. It makes new files there in its own memory, with their writes, renames and attributes, and saves each complete and in one change about 10 ms after it is closed. If anybody else, over S3, NFS or another mount, asks for anything in that folder, the master first has the mount hand over all it made. So all others see files as soon as they are closed, and never half of one.

**A file that replaces another** is renamed over it in memory too, as rsync does with a new version. The old one stays as it is in the cluster until the new one is saved, and one change then does both. So whoever looks, also after this machine crashed, finds the old file or the new one, each whole. A large file is saved in steps under a name of its own (`.NAME.new-NUMBER`) and renamed at the end; after a crash that one can be left over. If another machine replaced the same file while this one was cut off, both are kept.

A folder is held after three files were made or removed in it within ten seconds. When that went well with the last four folders, as when a program goes through all of a tree, the next is held before its first file. It stops when others want one of them back.

**New folders in a held one are made in memory too**, and saved about 10 ms later. Copying tools make folders one after another, and waiting for the masters each time was most of the time of an rsync. Three rules keep that safe:

- A folder is saved before anything in it, and after the one it is in.
- It is saved with a hold on it. So whoever finds it still has to wait for what is in it. If the hold can't be had, as when a master dies just then, the folder above isn't handed over until all in the new one is saved.
- If another machine made the same name while this one was cut off, the folder is kept as `NAME.conflict-NUMBER`, with what is in it.

**Files and folders are removed in memory too**, in a folder that is held. The names go to the masters a moment later, up to 500 in one change, one change after another and in the order they were removed in. So a folder goes after what was in it. While a program removes a tree, the folders it comes to next are held ahead, 16 at once. What keeps that safe:

- Whoever asks for the folder waits until all removed in it is gone in the cluster. So nobody sees a file after it was removed.
- `fsync` of the folder waits for it as well. If the machine dies before, the last few milliseconds of removing are undone.
- A machine that was cut off for longer than its lease removes a file only in the version it saw, and a folder only if it is empty. What others wrote meanwhile stays, and it is logged.
- A name that was just removed can be used again once that is saved.

Over NFS and S3, and with `--sync`, each removal waits for the masters.

A mount gives a folder back when it wasn't used for 2 minutes, or 10 seconds with more than 25,000 of them.

What that means for files and folders not saved yet:

- `fsync` of a file, or of its folder, returns only once it is saved, and all folders above it.
- **If the machine with the mount dies, new files and folders of the last moment may be missing:** about 10 ms, and up to some 0.3 s while a program makes them faster than the cluster stores them. Once a closed one has waited for 0.1 s, making another waits too. With a local disk it is up to 30 seconds. If a master or chunk server dies, nothing is.
- With `--sync`, closing a file always waits until the cluster has it. That is slower.
- If the machine is cut off for over a second, it can't be asked. Others then go on without it. If somebody makes a file of the same name in that time, both are kept, one as `NAME.conflict-NUMBER`, and it is logged.

### Content kept on a disk

With `--disk-cache FOLDER=SIZE` a mount or gateway keeps chunks on a disk of its own machine too, each one a file named by the hash of its content. Three things follow from that name. It is never out of date. What is read is checked, so nothing has to be flushed, and one that a power failure damaged is removed when it is found. And any number of processes can use one folder without knowing of each other: they rename files into place, and never change them.

Nobody knows how full it is in all. The files are spread over 64 folders by their hashes, so evenly, and each folder may have a 64th of the size. Whoever wrote a while into one looks through it, and once it is 15/16 full removes what wasn't used for longest until it is 7/8 full. The time of a file is that of its last use, to 5 minutes, so that reading writes little.

Reading looks in memory, then on the disk, then asks a chunk server. Writing puts a chunk there after the cluster has it. Nobody waits for that: if more than 32 MB is waiting to be written, chunks are left out.

A mount has a key of its own, which can be held to some buckets: see [Keys](#keys). Within those it can do anything, whoever the files belong to, as it is the mount's machine that checks users. Give machines whose root isn't trusted that far NFS or S3.

## Chunks: placing, keeping, deleting

### On the disk

Chunks are added to the end of **packs**, files of up to 512 MiB. All that arrives at about the same time is written together. Each record has the chunk's name, stamps and checksums, so **the index can be made again from the packs alone**, and is, if it is missing or damaged. A damaged place costs the chunks it is in and no others.

**The index never gets to the disk before the packs do.** It has no log of its own, and is written out once some 32 MB have changed; the pack is flushed right before that. So after a power cut the index can only lack something, which is then read from the packs. Were it ahead, it would say that chunks are there which aren't, and forget the old place of one that was being moved. Should a disk lose what it said it had flushed, a start still notices: the index notes how far into the packs it goes. If the pack ends before that, all chunks that aren't there are struck out.

Deleting only makes a note. When enough of a pack is garbage, what is left is copied to the current pack, flushed, and then the old one is deleted. That goes on by itself.

### Compression

Mounts and gateways compress each chunk with **S2**, a faster successor of Snappy, before they send it. That happens once for all copies. So the network, the disks and the copies between chunk servers all have the smaller one, and chunk servers never compress anything.

- **What doesn't get at least a sixteenth smaller is stored as it is.** S2 finds that out by itself: it takes longer steps while it finds nothing, and is through 1 MB of a photo or an archive in about 0.1 ms.
- **Each 16 KiB are compressed by themselves**, so that a part can be read without unpacking the rest. In tests that made chunks some 5 to 9% larger than with 64 KiB, as it was until the end of 2026; those chunks are read as they are. Put together they are still one block of S2, so nothing about how chunks are stored changed. In those stored before 0.3.0, any part can refer to what came before, and all of the chunk is unpacked for a part.
- **A chunk's name is the hash of its content before compression.** So the same content is the same chunk, whether it was compressed or not. It is checked against that where it is stored, where it is read, and by the regular look through all chunks.
- `compression = "off"` in `[s3]` or `[nfs]`, or `--compression off` for a mount, turns it off for what is written there from then on. All read both kinds.
- What was stored before stays as it is until it is written again.

### Writing

1. The gateway chooses chunk servers on different machines for each chunk, by advice that the active master gave with a dated **ticket**. For small files that saves asking each time. For chunks it thinks are stored already it says so.
2. It sends each chunk to all of them: as many as the bucket's write copies, which can be fewer than its copies. Each stores it, and answers with a receipt: its disk, and a **stamp**, a random number for this one copy. A chunk of more than 64 KB is sent to the first of them, which passes it on to the next while it stores it, so this machine's network carries it once. One on this machine is always sent to directly.
3. If one fails it asks for another. With fewer machines than the bucket's **write copies** the write **fails**.
4. It sends the metadata change with the receipts. In the log, in order with everything else, it is checked: enough copies on different machines, none being deleted, ticket not expired. Otherwise, also when a chunk said to be stored isn't, it is refused, and the chunk is uploaded again.

**A file that a mount keeps changing in small synced steps gets a journal** on the chunk servers. A step is then safe after one round trip, without the masters: see [journals.md](journals.md). The masters have metadata only, never the content of files.

**Copies beyond the write copies** are made after that. As the active master applies the change it notes each chunk that is on enough machines for the write, and on too few for the bucket. It has other chunk servers fetch those from the ones that have them, 32 at once, and from the machine that wrote them last, as that one's link is busy sending already. The master knows it by the address the change came from, which isn't kept. Many are recorded in one entry. Fetching them goes before the chunk servers' other work in the background, and isn't held to `repair_mbps`, as the time with fewer copies should be short. One that fails is tried again for some 15 seconds.

The note is only in the active master's memory. If that dies, or more than 500,000 are waiting, the look through all chunks finds them, as it finds any with too few copies. A new master starts with one. If a machine is down, its copy goes to another one. If there is no other, it is made when that one comes back.

In the log, a bucket without write copies needs all of them.

Chunks are never changed in place.

### Reading

**A copy on the same machine is read first**, as that takes nothing of the network. A client knows it by its address being one of the machine's own. Otherwise one is chosen at random. If a copy can't be read or is wrong, the next one is. If a server takes more than 3 seconds, as one with a disk that hangs, another is asked as well and the first answer is taken. For the next 30 seconds that server is asked last.

**What is read in order is fetched ahead**: up to 16 MiB or 16 chunks, whichever is more, 32 chunks at once, and never more than a quarter of `content_cache_mb`. A file can be read in order at up to 8 places at a time.

**What is read here and there is fetched in blocks of 4 KiB**, and only those that are asked for. So a database that reads 4 KB gets about 4.1 KB in one round trip, not 1 MiB. Whole chunks are got

- when at least half of one is asked for, or it has 16 KiB or less;
- once 256 KiB, or a chunk if that is less, were read in order;
- for files of up to 64 KiB.

The same goes for small ranges of an object over S3, if it has more than 16 KiB.

**A block is checked too, at both ends.** A chunk's name says whether all of it is right, and nothing about a part. So the chunk server makes a checksum (CRC-32C) of each block in memory when it has checked all of a chunk against its name: as it is stored if it has 256 KB or more, and otherwise the first time a part is asked for. After that it reads only the blocks, checks them, and sends the checksums along, for the client to check again. The chunk's name and the block's number go into each, so a block from somewhere else is noticed.

- If a block is wrong, all of the chunk is read and checked. If it is damaged the client is told, reads another copy, and reports this one.
- The checksums take about 1.3 KB for a chunk of 1 MiB. Up to 64 MB of them are kept for each disk (`sums_mb` in `[chunks]`), which is enough for some 50 GB. For what is read here and there beyond that, chunks are read whole more often on the chunk server's disk, though not over the network. They aren't stored, so after a restart they are made again, when a part is first asked for.
- A client relies on the chunk server for what a block's checksum is. When it gets a whole chunk it relies on nobody.
- With a disk cache, a chunk of which 8 parts were read is fetched whole, as that cache has only whole ones.

**Small files are fetched ahead** when a program reads the files of a folder in the order they were listed in: up to 64 files, also in the folders listed after that one. Where they are is asked of the master for up to 17 at once. It goes by folder, so several programs, or one with several threads, can each read in another one.

### Where chunk locations live

In the log, not only in the chunk servers' reports. A new active master then knows at once where everything is, and "are there enough copies left?" is decided in one order rather than from what one master believes. The cost is a log entry for each batch of repairs. Reports are used to correct it: when a chunk server starts it lists what it has. Copies it should have but doesn't are asked about again by stamp, then struck off and repaired. Ones nobody knows are leftovers.

A disk can have a limit. It stops taking chunks a little below that (512 MiB, or a tenth of the limit if that is less), so that compacting, which writes before it deletes, has room as well. Journals and the masters' copies count towards it too.

**A full disk** is one with less than `min_free_mb` left, so that deleting can still work, as it needs room itself: for its note in the index, and for the packs that compacting writes. Something else can fill the disk to the last byte, so there is more:

- A file `reserve` (up to 16 MiB) is given up when there is no other room, and made again after. Only deleting and compacting get it. `reserve-start` (2 MiB) is for opening the index after a restart.
- With no room at all the index's files wait for some instead of failing, as Pebble ends the process when it can't write. What is there can be read meanwhile.
- When a disk is nearly full, compacting begins as soon as something was deleted, also in packs of which little is unused, and the master looks for unused chunks every minute or so instead of every 10. The waits before something is deleted stay as they are: they are there for messages that come late, and those don't come sooner on a full disk.
- Journals leave the same room free as chunks, those that are there already as well. A change that finds none is refused, and the mount saves the file through the masters instead. If there is no room for that either, the program is told so. What it was told is safe stays in the journal until there is room to put it in the file.
- The master chooses only servers with room. If too few have some, but enough are there, the answer is "full" and not "unavailable", so clients don't wait. Clients that hear so save what they write at once, and make no files in memory and no journals, as programs are to be told of it and not find out later.
- A lack of room never makes an unlock fail. If what was written under the lock can't be saved, others get the lock only once it is, also those on the same mount.

A disk is known by a number written on it, so a replaced disk is a new one, and its old copies are missing. A chunk server remembers which disk was where. If it finds an empty folder instead, it doesn't use it, as most likely the disk isn't mounted. `--accept-new-disks` says it was replaced.

After every start of a chunk server its copies are compared with the records once. Until then they don't count as "already stored", as a power loss may have taken some. If a chunk is stored again on a machine that has it, the record takes the new copy and the old one is condemned, because only the new one is known to be there.

On a chunk server the disk follows from the chunk's hash, with a chance in proportion to free space, so the same chunk goes to the same disk.

### Repair

The active master goes through all chunks steadily, and at once through those affected when a server or disk goes.

- **Too few copies:** a server or disk missing for less than the wait (5 minutes by default) is left alone, as most come back. Then another machine is told to fetch a copy from one that has it, checks its hash, and the new copy is recorded.
- **A server that was restarted** counts as having its copies. Each round compares the records with what the disks list before it decides anything, so what is missing is made again, and nothing else is copied. Only writes don't rely on its copies until all of them were compared.
- **Too many:** when a server returns after repair, or a target is lowered. The copies to be kept are **read and checked first**. Then the surplus one is condemned.
- **Damaged:** every read is checked by the reader, a whole chunk against its name and a part against its checksums. A damaged copy is reported, checked, replaced from a good one, and only then removed. If it is the last copy it is kept and reported.

A new master counts servers as missing only from when it took over, so a failover doesn't set off repairs.

Repair and scrubbing have limits on bytes per second and on how many run at once, and slow down further while clients are busy.

### Rebalancing and draining

A new disk or server is empty, and one whose limit was made smaller is too full. The active master moves chunks until every disk is about equally full for its size, which is its limit where it has one, and then stops.

**When.** It begins once a disk is more than `balance_percent` (5) points from the average fill, and goes on until none is further than 2 fifths of that, 2 points. A copy moves only if the disk it goes to is not fuller after than the one it left, so every move brings the disks closer together and moving ends, however old the numbers are. Where the machines don't allow more, as with 3 machines and 3 copies, it stops there.

**When asked.** `sennit server balance` has the active master begin at once, with a tenth of those limits: until all are within 0.2 points, or no chunk is left that a move would help. It works with `no_balance` too. The master only remembers it, so if it fails, ask again. `--stop` ends it.

**A move** is: a chunk server fetches the copy, flushes it to the disk, and reads it back. The master records it. Only then is the old copy condemned, after the other copies that stay were read, as for any copy too many. So a chunk has one copy more than it needs for a moment, never one fewer. Between disks of one machine a record has one copy for both, so the entry that records the new one condemns the old. Up to 256 moves, or 64 MiB, are flushed, read back and noted together: with a flush for each, small chunks went at a few MB/s on consumer SSDs. A write needs no flush, as its copies on other machines are new too and its file was just saved. Here an old copy that is safely on a disk goes, and without a flush a power failure of all machines could take a file that was saved long ago.

**What is on its way counts.** A condemned copy takes its room until `delete_wait` is over, so it is counted as gone already, and a copy just made as arrived before its server says so. How much that is on each disk is a figure in the records: to add it up takes seconds after a large bucket was deleted, and a new plan is made every 5 seconds. Without this the same data would be moved again and again while the source still looked full.

**It gives way.** It has a rate of its own (`balance_mbps`, 50), waits a little for repair and for the copies of what was just written, and chunk servers let clients go first. Nothing moves while a chunk server is down or restarting. A disk that a copy couldn't be made on, being full or failing, is left alone for 30 s, or until its server is restarted. `no_balance` switches it off, and `sennit maintenance on` until somebody ends that. That is a mark in the metadata, so the next master keeps to it. With it servers and disks that are missing count as away for a moment, however long it is, so repair doesn't copy for them. Only the saving of files from their journals goes on without them after the usual wait.

**If the master fails** in the middle, what it leaves is a chunk with a copy too many, or a copy that no record has. The next one removes the first from the fullest disk, and the second after the usual wait.

**Draining** empties a server (`sennit server drain NAME`) or one disk (`sennit server drain NAME FOLDER`), and asks first unless `--yes` is given. It gets no new chunks. A server's chunks are copied to other machines as for one that is lost. A disk's are moved, to another disk of the same machine if that is the best there is, at the repair rate, also with `no_balance`. `status` shows how many chunks are left, then that all are copied elsewhere and only being deleted here, and then that it is empty and can be taken away. The copies on a server being emptied count until there are others, so its chunks aren't reported as having too few. Once a chunk has its copies elsewhere the next round starts as soon as the one going on ends, and deletes what is left. `server undrain` takes it back. What has nowhere to go stays: with 3 machines and 3 copies a whole server can't be drained, and nor can a machine's only disk.

Where a copy may go and which of several is in the worst place are decided in one file, `internal/master/where.go`, for writing, repair and rebalancing alike, and for buckets with rules in `internal/master/fit.go`.

### Rules by tags

**One function decides** whether copies are where they belong: `Demand.Fit` in `internal/meta/place.go`. It matches the copies a rule asks for with the disks there are, each on another machine, so that as many as possible are right (bipartite matching). For writing, repair, removing, rebalancing and draining it is the same one. A chunk that several buckets use has to suit each of them.

- **Being safe comes before being in the right place.** The log only accepts a change, or gives a copy up, if there are enough copies on as many machines as there can be. Tags aren't part of that. So a wrong tag or rule can move data, but not lose it.
- **How many machines there can be** follows from all disks that are registered, up or not. With 3 copies for `ssd` and SSDs in 2 machines it is 2, and the third copy goes on another SSD of one of them. A machine that is down still counts, so nothing is put together because of a restart.
- **What is at the wrong place** the look through all chunks finds. A change of tags or rules starts one. It is moved as in rebalancing, at `balance_mbps`, also with `no_balance`: the new copy is flushed, read back and recorded before the old one is condemned.
- **Rebalancing** looks at the disks of each rule by themselves: full SSDs and empty HDDs aren't uneven if nothing may move between them. For chunks without a rule it is as before.
- A disk being emptied is emptied within the rule. If there is no room there, a copy goes anywhere, and moves back later.

### Archiving

With each bucket that uses a chunk its record has when a file there was last written with it, by the log's clock. A bucket with a rule for archiving asks for other places once that is long enough ago. Nothing is recorded when the time comes: every look through all chunks finds those that are due, and moves them like any that are at the wrong place, at `balance_mbps`.

Clones take the time over from what they are made of, and so does a chunk that small changes were put together in. Writing the same content again sets it, as `sennit promote` does, which also has the chunks moved at once.

Chunk servers noted reads before, and chunks that were read came back by themselves. That took memory on each, a daily backup kept all in use, and nobody could tell where a file was.

### Deleting

This is where deduplication is dangerous: a chunk nothing uses can be wanted again just as it is deleted. Nothing is deleted without first being **condemned** in the log.

1. Each chunk's record counts its uses, by bucket. The number of copies it needs is the highest target among buckets using it.
2. At zero uses it waits (10 minutes by default, `unused_time`). A new use in that time takes it back.
3. Then an entry condemns its copies, by stamp. When that entry is applied the uses are checked again: any use that came first in the log stops it. Any that comes later is refused and has to upload.
4. After another wait (10 minutes, `delete_wait`) chunk servers delete the copies with exactly those stamps.

So the space of a file that was overwritten can be used again after 20 to 30 minutes. One that was deleted stays readable for another hour, for who has it open elsewhere (`removed_time`). The waits are for the cases the counts can't cover: after a power cut on all masters the last second of the log can be gone, and the metadata refer again to what was just given up. **Metadata restored from a copy older than these waits can refer to chunks that are gone.** With daily copies to restore from, set `unused_time` to more than a day.

These times are kept in the metadata, so all masters judge alike. A master that becomes active sets them to what it has configured, so to change them, give all masters the same ones and restart them, one after another.

A chunk uploaded again gets a new stamp, even where the old copy is still there, so a delete order for the old stamp can't touch it.

Surplus copies go the same way, and the check when applied is that enough others remain that aren't condemned. Leftovers from abandoned uploads are condemned after 24 hours, far longer than a ticket lasts (1 hour), so an upload still on its way is never one.

Chunk servers also keep the highest epoch they have seen, and refuse orders from a lower one. That is a second barrier: an old master can't condemn anything to begin with.

Times come from the active master and are kept in the log, where they only go forward. A clock that jumps ahead expires tickets along with everything else, so uploads are retried rather than lost.

## Users: on the masters

Users and which buckets they may read or write are in the same log. The other choices were each S3 server's configuration, which has to be kept the same by hand and can't be changed at once, or gossip's `kv`, where a removed user could come back by a merge. Here creating a user with access to a bucket is one change, and it survives failover.

Secrets are stored encrypted (AES-256-GCM) with a key derived from the cluster key, so a copy of a master's disk doesn't reveal them, unless it has the cluster key too. S3 servers never get the secret: the master gives them the signing key for one user, one day and one region, which is all that checking a signature takes. They keep it for 30 seconds, so a removed user can go on for that long.

**A user is one record for all ways in**: S3 keys, buckets, access to the web UI, and by the user's access key a token. So there is one place to look at and one to delete.

**A bucket's policy is kept by the masters as text, and S3 servers go by it**, asking for it again after 5 seconds. The masters can't: they see an S3 server's requests, and not the address or the header that a condition is about. So it guards against S3 clients, and an S3 server itself could pass it over, as it could the rights of users. What nobody may pass over, the locks, is in the masters. A policy that a server doesn't understand, because a newer one took it, lets nobody in. The masters don't check the text either, or a new version that knows more would make their states differ.

**Passwords for the web UI** are hashed by the active master (PBKDF2 with SHA-256, 600,000 rounds, a salt each), and only the hash gets into the log. The master compares them too, two at a time, so no web UI server ever has a hash. Those limit the wrong ones: 5 a minute from one address, 50 from all.

**A login is a signed cookie** with the user's access key and the time when the password was set. What the user may do is not in it: a web UI server asks the masters, and keeps the answer for 2 seconds. So less rights, a new password or a deleted user count at once for who is signed in already. While no master answers, those who are signed in can go on looking at what is known.

**Read only is enforced on the web UI server**, for every request that isn't a `GET` and in one place, so a new page can't forget it. The page hides the buttons as well.

**A token is a key** as in the next section, with the roles `mount` and `nfs`, and `admin` if the user has control when it is made. When that is taken away the token ends, as its certificate can't be changed. Its record names the user in place of buckets, and the masters read the user's when either changes. So nothing has to be kept the same by hand. For control it is held to the user's buckets with files all the same. That guards against mistakes, not against its holder, who could make a user with more.

## Between the parts

All use mutual TLS 1.3, and each side shows a certificate from the cluster's authority. This proves both ends belong to the cluster, says which part each is, and encrypts what they say.

Gossip is encrypted with a key derived from the cluster key, so only parts that have that join it: masters, and others that were given it. The election is among masters. Nothing else depends on gossip. Of parts with keys of their own the masters know by what they ask: chunk servers say hello, and gateways and mounts keep a session.

### Keys

**The cluster key** is one 32-byte secret, the root of all. The authority's key (ed25519) is derived from it, and so are those for S3 secrets, copies of the metadata and gossip. Masters need it. Anyone with it can do anything.

**Every other part has a key of its own**: a private key made where `sennit key create` runs, and a certificate for it with an id, a name and roles. Only the public key is sent. The active master signs and notes the name, roles and buckets in the log.

**Rights are in the masters' records, not in the certificate**, so they change at once and without a new file. A certificate only proves who somebody is. It lasts for ever, but is worth nothing without a record.

**The version** can't be in a certificate that is stored. So a part makes a second one each time it starts, for the same key and signed by itself, with the version in it. The other side looks at the version first, and refuses another one with the reason, as before.

Who may ask what is in two tables, and what isn't in them is refused:

- **By path** (`internal/wire/access.go`), before anything of a request is read. Only masters may use the log, delete, verify, copy and list chunks, or have a master take over. A chunk server may say hello, only as the name in its key, and read others' chunks.
- **By command and query** (`internal/meta/access.go`), on the active master: which roles, and for a key held to some buckets, how to find the buckets it is about. A test fails if one has no entry.

**A key held to some buckets** is checked on the active master before a command goes to the log, from memory and the state there. No request takes a trip more. That the state can change before the command is carried out does no harm: a file never changes its bucket, and no file number is used twice.

- A bucket it has no right to is answered as if it wasn't there, and so are files in it.
- For reading only means no change at all, times included, and **no locks**. Reading needs none.
- What names two places needs the right to both: a source to be read, a target to be written.
- Sessions, locks and watchers belong to the key that opened them. Another key can't go on with one or end it.
- A watcher is told of changes in its own buckets only. Where the bucket can't be found out, because it is gone, it is told to forget everything.
- New files get only numbers that were given to the same key. Otherwise it could take another's number first.
- **An S3 server** gets the signing key only of users who can do no more than its own key. With a signing key one can sign as well as check, and so be that user at another S3 server for a day.

**Receipts.** A gateway stores chunks and then tells the master where they are. A made up receipt would take the place of the record of a real copy, which would then be deleted, also for other buckets with the same content. So chunk servers sign receipts with a key that only they and the masters have, and the active master takes no others from anybody, but who holds the cluster key and could make them itself. It looks at them before the change goes to the log, which takes some 2 µs for a small file. A copy that it had made itself, or that was found on a disk, is recorded with a receipt as well: another part may have that server's address. They count for 7/8 of `delete_wait`. After that the copy may have been deleted, and the chunk is stored again. A change that is asked for again, because the first answer didn't come, isn't refused for receipts that got too old meanwhile: it goes to the log without them, and gets the first answer if it was made.

**Chunks are read by their hash.** That is 32 bytes which only the masters tell, to those who may see the file, so knowing one is the right to read it. Chunk servers don't know buckets. It follows:

- Who once might see a file can go on reading the chunks whose hashes they noted, as long as those are stored and until their key is revoked.
- **Whether some content is stored can be found out by who already has that content** (or can guess it, all of a chunk): the master says so to spare the upload. Whose it is, isn't said. Preventing that would mean uploading everything again that another bucket has.
- How busy others are shows: numbers of log entries, how full disks are, and how long answers take.

**Revoking** deletes the record. The active master refuses the key from then on, also on open connections and for a request that waits. Chunk servers say hello every 2 seconds with a checksum of the ids they know, and get the new list if theirs is another. They keep it on disk, and go on with it when they can't reach a master. One that is shown a key it doesn't know asks at once, so new keys work immediately.

**What a stolen key can do.** One for a mount: anything with the files in its buckets, and what is above. It can also fill the disks, as anybody who stores chunks can, and ask for copies to be checked. One for a chunk server: read any chunk whose hash it knows, which are those it has and is told to copy; say that it has lost copies or where it is; and pose as that server, but not as a master. Whom one talks to is only checked to be a chunk server, not which. So on a network where it can take another one's address it can stand in for that too, but not give that one's receipts. It can't list files or buckets. One for `admin`: everything, except to read S3 secrets or make itself a master. One for `ui`: as good as that, as it can make a token for control.

NFS clients aren't authenticated. NFS servers accept only listed addresses, loopback by default, and believe the uid a client gives.

### Another cluster key

The key can be changed while the cluster runs: [how](keys.md#another-cluster-key). A `cluster_key_file` may have two, the new one above the old one. Who has both shows a certificate from each one's authority, both for the same public key and saying the same, and believes either. So during the first round everybody can talk to everybody, whichever they have.

**Parts with keys of their own** ask the active master every minute, and within seconds when they are shown a certificate they don't know, whether they have all authorities there are. If not they get a certificate from each, for the same private key, and the list signed by all of them. A part takes a list only if

- each authority in it signed it, for this very key, and
- the newest that the part knows is in it, and what comes after that one in the list was known before.

So an answer from before the change can't bring the old key back, and who has only the old one can't add another once a part knows the new. It writes its key file first, whole or not at all, and only then says so. The masters note in the log which key was the newest for it.

**What is made with the key** changes over when all masters have the new one, which they tell each other: receipts of chunk servers (masters take both meanwhile), and S3 secrets, which the active master encrypts anew. Gossip goes over when all in it have the new key, and back if somebody comes who hasn't. Copies of the metadata are made with the newest, and can be read with either.

**When the old one goes**, open connections of who shows only that are refused too: each request is checked against what is believed now, not what was at the handshake. So a part that has taken a new certificate opens new connections, and lets those from before end with what was asked over them. `sennit key rotate --finish` refuses while a master, a part or a secret still depends on the old one.

**What it doesn't undo:** while the old key is good, its holder is as good as a master. They can make keys, read secrets, and mislead a part that hasn't heard of the new one yet. So it shuts them out from the end of the change on, and what they did before has to be looked for.

### Connections, versions and alerts

**Connections are kept.** Between two processes there is one for short requests and up to four for content, each carrying many requests at once, so no request waits for a new connection. One that wasn't used for 5 minutes is closed (`idle_time`), and one that gives no sign of life for 4 seconds while an answer is due is given up.

At most 1024 requests, with 256 MB in them, are worked on at once over one. Who asks keeps to that and has the rest wait on its own side, so the other side always goes on reading: pings are answered and what was given up ends, however busy it is. What others may be waiting for has places of its own: the log, and a gateway's word that it has forgotten something. A side that sends more than was agreed is cut off.

**A second network** can be used between chunk servers (`replication_listen`). Each tells the active master its address there. The master puts the addresses into its requests to fetch a chunk if both sides have one, and doesn't store them. The server that fetches tries that way first. If it doesn't work it uses the first network, and doesn't try the second again for 30 seconds. Writes from clients, and what masters send each other, stay on the first.

**Versions.** Each version works with the one before and the one after, by the second number. The version is in what each side shows of itself (see above) and in gossip, and each side refuses one that is further away and says which it is. So machines are updated one after another. Masters are the delicate part, as all must make the same of each entry in the log. So the state has a *level*, the version that all masters and chunk servers have reached. The active master raises it once it has heard so from every one of them, and only from then on may it put entries in the log that the version before doesn't know. A master that finds one it doesn't know stops, rather than going on with another state than the rest. `test/upgrade.sh` goes from one version to the next under load.

**Stopping the active master.** It hands over first. New requests wait at it, those begun end, and its own work stops. Then it tells the next one who has which lease, what each watcher hasn't heard yet, who holds which folder, and which chunk servers are up. The next one needn't wait for leases to run out, as it knows them all, and what mounts have in memory stays good. That is only right if nobody else was active in between. Another would have begun its epoch with an entry in the log, so the next one compares: if its log, before its own first entry, doesn't end exactly where the other said, it forgets all that and waits as after a failure. And who has handed over, or tried to, is never active in that epoch again.

**Alerts.** The active master looks at its status every 10 seconds, notes what is wrong, and tells it by email or webhook once that has lasted. What was told is in a small list that it gives the other masters after each change and every minute. Each keeps it in its data folder, and who becomes active takes the newest that any of them has. It isn't in the log, as a master of an older version would refuse a command it doesn't know, and then no longer have the same state as the others. The price is that a message can come twice. Metrics show what that same look saw, so a scrape asks nothing of a master. [Monitoring](monitoring.md) has the rest.

**The web UI's graphs** come from counters: chunk servers count what clients read and write and what they fetch from each other, and tell the active master with the rest of their state. The UI asks for the status every 5 seconds and keeps the figures itself, in memory: an hour of them, and a day by the minute. So they go on when another master takes over, and start anew when that UI is restarted. Each UI has its own.

## Would CRDTs do for the file metadata?

A CRDT is data that several machines change without asking each other, and that always merges to the same result.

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

## Writing to disk

Few writes and flushes are wanted, as consumer SSDs are slow at flushing (fsync) and wear, **and no lost files**. So what protects a write is that it is on several machines, and disks are told to store it in the background:

`flush_every`, for `[master]` and `[chunks]` each, is **"1s"** by default. Everything written in that time is flushed at once. `"0s"` flushes before each answer.

| | "1s" (default) | "0s" |
| --- | --- | --- |
| A process is killed or crashes, anywhere | Nothing lost | Nothing lost |
| **One machine** loses power, crashes or is destroyed | **Nothing lost** | Nothing lost |
| One disk is lost | Nothing lost | Nothing lost |
| **Most or all machines lose power at the same moment** | **Up to about the last second of changes can be gone.** A database written in it may be damaged, and a file made or replaced in it unreadable. Files that weren't changed are untouched | Nothing lost, if the disks are honest about flushing |
| All masters are lost for good | All that was done since the last `sennit master backup`, or everything without one | The same |
| As many machines as copies are lost for good at once. For what was just written: as write copies | Chunks that were only on those | The same |

What is saved first doesn't matter for the last second: after such a cut the masters go back to the newest log any of them has. Chunks that this log refers to and that didn't reach a disk are found by the check after every start, and reported. The log, the chunks and the journals each go back to when they were flushed last, which isn't the same moment. So what is left needn't be a state that a file ever had, as a database expects.

**A disk that hangs** is worse than one that fails, as nothing says so. After 10 seconds without an answer a master with such a disk gives up being active, and a chunk server reports the disk as failed and takes nothing more on it. Until then writes wait. When the disk answers again it is used again. What a master was writing then doesn't count, and the next entry goes over it.

**A UPS that shuts the machines down closes this gap**, as a proper stop flushes everything. The other way is `"0s"`. What it costs is in [benchmarks.md](benchmarks.md).

Whether a disk honours a flush can't be checked. The SSDs meant for this have no power-loss protection.

## Pebble and packs, and not Badger

The choice between Badger and files went to what is faster, simpler, scales to 100 million files and is easier to recover. Both of the first two were measured, and wrote about 35 bytes for each byte of a small file with flushing on, with one or two flushes for each file. So:

- **Chunks are in packs**, which write 1.0 to 1.2 bytes for each.
- **Metadata is in Pebble**, the storage engine of CockroachDB: changes collect in memory and are written in batches. It isn't all kept in memory with snapshots, which was considered, because 100 million files would take tens of gigabytes on each master, and a snapshot would write all of it each time. Pebble writes what changed.
- **The log is SennitFS's own**, files that are only added to. The state can be behind it on disk: after a crash the log is applied again.

## Not in this proof of concept

- S3 ACLs, and policies beyond [what is written](policies.md).
- NFS with Kerberos. A client's word is taken for who its users are.
- NFS locks being reclaimed after a server restarts. They are lost, and the client is told.
- Extended attributes and POSIX ACLs. Zones: it is for one LAN.
- The `knot` plugin.
