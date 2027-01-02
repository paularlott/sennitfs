# SennitFS: design

SennitFS is shared storage for a LAN. Files are kept in fixed-size chunks on several machines and are accessed over S3, NFS, or SennitFS's own mount on Linux. It is one Go binary and needs no other services. A sennit is braided cordage, which holds when one strand parts.

SennitFS is alpha software. What was checked, and how, is in [testing.md](testing.md). This file describes how SennitFS is meant to work and why.

## What it promises

1. **A metadata write is acknowledged only once a majority of the configured masters has it.** With 3 masters, one can be lost at any moment, in any way, without losing an acknowledged write. By default "has it" means in memory, and on disk within about a second: see [Writing to disk](#writing-to-disk).
2. **Metadata never refers to a chunk that isn't recorded on the bucket's number of disks, each on a different machine.**
3. **An old active master can't change anything.** The reason isn't that its lease ended or that its clock says so, but that a majority has promised, on disk, to refuse it.
4. **When SennitFS can't keep those promises, it stops accepting writes** rather than accept writes it may lose.

What can still be lost is in the table under [Writing to disk](#writing-to-disk).

## The parts

| Role | Does | Keeps |
| --- | --- | --- |
| Master | Manages buckets, folders, files, S3 users, chunk locations and repair. One master is active, the others follow | The log, in files of its own, and the state, in Pebble |
| Chunk server | Stores chunks on one or more disks | Large files that chunks are added to, and an index of them, on each disk |
| S3 server | Serves S3. Any number | Nothing |
| NFS server | Serves NFSv3 and v4.0. Any number | Nothing |
| Mount | `sennit mount`: gives a Linux machine access to the files through FUSE, without NFS in between | Nothing |
| UI | Serves the web pages and their API | Nothing |

One process can run any mix of roles, but a mount is always a process of its own. S3 servers, NFS servers and mounts are called gateways below. They ask the active master about files and move chunks to and from chunk servers directly, so file data never passes through a master.

All parts use the `gossip` library to find each other. Among the masters, its `leader` package chooses which one should be active.

## Why the leader alone isn't enough, and what makes it safe

`gossip/leader` (v0.34.0) provides a leader that is elected by a majority and has a lease. Its source shows that:

- The vote request has no field saying how recent the candidate's data is, so a stale master can win.
- Votes are kept in memory only. A restarted voter waits out a lease before voting, which prevents two leaders but not a stale one.
- The term after a full restart is taken from the clock.

So SennitFS treats the leader as **advice: "you should try to be active"**. Safety doesn't depend on it in any way. If the advice were wrong, or named two leaders at once, writes could stall but not be lost. The tests do exactly that: they appoint masters at random, several at a time.

What makes it safe is a log on the masters, `internal/mlog`:

### The log

Every change is a numbered entry. Each master keeps:

- `promised`: the highest epoch it has agreed to follow. It refuses anything from a lower one. This value is always flushed to disk before it is used.
- the entries, each with its index and the epoch it was written in.
- the state that results from applying the committed entries in order.

An epoch is `round × 65536 + the master's number`, so two masters never use the same one. The numbers are explained [below](#adding-and-removing-masters).

**Taking over.** When the leader package names a master, that master:

1. picks an epoch above any it has seen, and saves its own promise of that epoch;
2. asks all masters to promise the epoch. Each saves the promise **before** answering, and answers with the epoch and index of its last entry;
3. needs promises from a majority, itself included;
4. finds the newest log among those answers: highest last epoch, then highest last index. If the newest log isn't its own, it first copies the entries it lacks from the master that has it;
5. adds an empty entry in its own epoch. Once a majority has that entry, everything before it is committed too. Only now is the master active. It answers requests after waiting until all leases given by an earlier active master are over ([below](#keeping-metadata-in-memory)).

Any acknowledged write is on a majority, and two majorities always share a master, so step 4 always finds the write.

**Writing.** The active master writes the entry to its log and then sends it to the others. This order matters for recovery, described below. When a majority has saved the entry, it is committed and applied, and the client gets its answer. A master accepts an entry only if the entry before it matches (same index and epoch), so logs can't have gaps or diverge unnoticed. Entries on a follower that conflict with the active master's are replaced in one transaction.

**The active master works on a change while the change is being sent to the others.** It works out what the change does, and keeps the result to itself: nobody can read it, and nobody is told. Once a majority has the entry, the result only has to be put into the state. If another entry ends up in that place in the log, the result is thrown away. So a client that waits for a change waits for the network or for the work, whichever takes longer, and no longer for both. The order of changes and the rule for when a change counts are unchanged.

**The records that nearly every change needs** (the session, the bucket, the last files and folders used, the list of servers) are also kept in memory by each master, about 16 MB at most. All changes go through a single place, which keeps these records up to date, so they are never older than the state on disk.

An entry from an earlier epoch is never counted as committed because of its copies alone, only through a later entry in the current epoch (step 5). Without that rule, an entry that a majority holds could still be replaced (Raft paper, figure 8).

**Reading.** An active master that has been cut off doesn't know it. Before answering a read, it confirms with a majority that no higher epoch was promised. Reads that arrive together share one check. No clocks are involved.

**Is this Raft?** The log rules are the same ideas as in Raft, Viewstamped Replication and Multi-Paxos, because they are the known way to get this property. What is missing is Raft's own election: the gossip leader chooses who tries. No code was imported, and gossip isn't changed.

The other masters learn that an entry is committed along with the next entry, or after 3 ms if none follows. Telling them immediately would hold up an entry that comes just after, because each master is sent one thing at a time.

### Masters that come back with old data

A majority only protects a write if masters don't forget what they acknowledged. A master that was restored from an old copy of its disk, or given a new empty disk, has forgotten. LeilFS's failure is close to this. So:

- Every second, each master tells the others its `(promised, last epoch, last index)`. The others save it: they are its *witnesses*.
- When a master starts, it asks the others what they last heard from it. It takes part only after enough of them have answered for a majority, which it would need anyway.
- If a witness remembers more than the master has, or the master's disk is empty, the master is **recovering**: it doesn't promise, doesn't count towards a majority and can't be active. It needs an answer from **all** the other masters. The active master saves an entry before it asks anybody to acknowledge it, so whatever the recovering master acknowledged and forgot is known to the master that asked. The recovering master then takes the highest promise among the answers, and follows the active master until it has at least the newest log position among them.
- If another master turns out to be recovering too, all masters are asked again. Recovery continues only if no more masters have forgotten than may fail (with 3 masters, one).
- **After a power cut** a master may lack the last second of its log. It knows this, because it wasn't stopped properly and the machine has been restarted. It recovers in the same way, but because its promises are all there, it doesn't count against that limit. For the same reason, once it knows how far its log must reach, it may promise an epoch to a master whose log reaches at least that far, and may confirm that no higher epoch was promised. Its own log still doesn't count. So a cluster whose machines all lost power starts automatically once **every** master is back, with the newest log any of them has. If one never comes back, `--trust-master-data` starts the cluster without it.
- When every other master answers with an empty log, no write was ever acknowledged, and the master starts as a member of a new cluster.
- Entries that only this master had are gone with its disk, and were never acknowledged. The other masters remember for a little longer that it had them, so it notes how far those entries went. If it is restarted at that moment, it isn't mistaken for a master with old data again: that would count as a second master that has forgotten.
- **The entries it copies can be of a later epoch than it has promised**, if another master took over meanwhile. It then promises that epoch as well. Otherwise the previous active master could still send it an entry that contradicts what it has, and it would stop.
- It copies what it lacks from the master with the newest log, whether that master is active or not: of two masters, neither can be active without the other, and gossip elects nobody until a majority is ready.

A recovering master counts as a failed one. With 3 masters, a restored master plus another failure stops writes until that other master is back.

**The gap that remains.** SennitFS notices old data only if a master that can be reached remembers more. If a master is restored from a copy while the only other master that saw its last writes is cut off, nobody can tell, and those writes can be lost. With 3 masters that is two failures at once. So **start a master restored from a backup with `--recover-master`**, which makes it catch up whatever the others say.

If more masters lost their data than may fail, none can be trusted and the cluster stays stopped. `--trust-master-data` starts a master all the same, and says that acknowledged writes may be lost.

**An original master that never received an entry counts as one that forgot**, if the masters were changed before it was reached again. It can't tell that case from having lost its disk. So if another master really loses its disk at that time, that can be one too many. The cluster then stops, with nothing lost, although it would be safe to continue.

### All masters lost: starting again from a copy

`sennit master backup` stores a consistent copy of the state, taken from a master that follows. The copy is a compressed snapshot with a checksum made with the cluster key. Copies are never created automatically. Copies on chunk servers are plain files next to the packs, in `masters/`, and no record mentions them.

A copy is old, and chunk servers, gateways and old masters may remember more than it contains. Everything they agreed on after the copy was taken must lose its meaning. So `sennit master rescue` begins **another cluster** with the same content:

- **It has one master**, with the name and address in its configuration. The copy says who the masters were, but not which of them will come back. The others are added like any new master. Until then there is only one copy of the metadata, and `status` says so.
- **The name of a cluster says when it was rescued**: it begins with the epoch the new log starts at, or 0 for a cluster that was never rescued. The name is part of the set of masters, and is sent with each message between them. A master of an earlier cluster stops permanently when it meets a master of a later one. Two clusters that were rescued from the same copy leave each other alone. The gap: if a majority of old masters starts where it can't reach the new master, the old cluster continues on its own.
- **All numbers jump** beyond what the old masters can have given out: epochs, log positions, and the numbers of files, buckets and sessions.
- **Sessions, locks, and uploads allowed before the rescue** don't count.
- **No chunk server counts as compared with the records**, even one that kept running, until all its chunks have been compared. Before that, an upload could rely on a chunk that was deleted after the copy was taken.
- **Unknown chunks are kept** for `rescue_wait`, 30 days, if they were stored before the rescue or in the hour after it. Chunks that the copy listed as unused are forgotten, and so are kept as well.

The versions of files go back to what they were in the copy. A gateway or mount that kept running may prefer the newer version it remembers, so gateways and mounts must be restarted.

**With one master left, `sennit master promote` does the same with that master's own data.** Everything above applies, with these differences:

- **It first applies its whole log,** also entries that it doesn't know to be committed. An entry that both of two masters have is acknowledged, but the one that isn't active only learns that with the next message. If the active one is lost in between, a copy of the other's state lacks the entry. Entries that were never acknowledged can come along too, which is allowed: nobody was told that they failed.
- **With two masters, nothing that was acknowledged is missing,** as both have it. That isn't so for a master that is recovering, which is said, or with more masters, where a majority can be without this one.
- **The other one can't have gone on.** One of two is no majority, so even if it is only cut off, it acknowledges nothing. If both are promoted, they are two clusters, and nothing can prevent that.
- **Nothing is changed until the end.** The new data is made beside the old, and then two folders are renamed.

**Why not from the chunk servers alone?** Chunks don't say which file they belong to. Writing that with each chunk would make every small write more expensive, for something that should never happen.

### Adding and removing masters

A majority only means something if it is clear what it is a majority of. So the set of masters is itself an **entry in the log**, with the name, address and number of each master, and it changes as in Raft's single-server change:

- **An entry with another set counts from the moment it is in a master's log**, committed or not. Sets are flushed to the disk immediately.
- **One master at a time is added or removed**, and only by an active master that has committed an entry of its own epoch, when no other change is open.
- **Until that entry is committed it takes a majority of both sets**, the old and the new. For Raft the new set is enough, as its servers never forget. Our masters may lose a disk and then ask the others, and those may only know the old set. With both majorities, whichever set they use, at least one master among them knows better.
- **Of several sets that aren't known to be committed, only the last counts.** It was proposed after the active master had committed an entry of its own epoch, and the set before it. So an earlier set is either in that same log and followed by this one, or can't be committed any more. It may still be in the old log of a machine that is no longer a master. This isn't true for the set that the log begins with, as nothing is committed before it: there, all sets count.
- **A master that is being removed is only given another number, to be added again, once a majority knows of the removal.** Until then the removal may need its vote, which it can't give under another number.
- **Before proposing the entry, the active master asks majorities of both sets whether they are there.** An entry that can't be committed would stop all writes, and can't be taken back.
- **A new master catches up first**, without a vote, until it is less than 1,000 entries behind. The request to catch up names a random number that the new master makes up at each start. So a late message can't turn a machine whose disk was replaced meanwhile into a master. The random number isn't kept on the disk, as an old copy of that disk would have it too.
- **A master can only be active if it is in every set that counts.** A master that was just added might not yet be known to a master that must ask all the others.
- **The active master doesn't remove itself.** It asks the master with the longest log to take over, and that master removes it. Removing the last master is refused.
- **A change is done when a majority knows it is committed**, not only the active master: one more entry is committed after it. Otherwise the active master could lose its disk, and the others would still need a master that was removed and is gone. So keep a removed master's disk until `master remove` says it is done.
- **An active master checks the set again after copying a newer log**, as the masters may have changed by then.

**Numbers.** An epoch is `round × 65536 + the master's number`. Each master gets the next number when it is added. No number is given twice, not even to a machine that comes back under the same name. So epochs, witnesses and acknowledgements of the previous master are never mistaken for those of the new one. A number that was offered to a master that then wasn't added can be offered to another master, so name and number are always compared together.

**What the other rules mean when sets differ:**

| Rule | With sets that change |
|---|---|
| Witnesses | Are kept by number. A master that starts uses all sets that count, and needs a majority of each |
| All other masters must answer a recovering one | All others in the newest set that *any* of them knows to be committed, and in each later set that may have been committed. Whoever asked this master to acknowledge something was active, and so is in one of these sets |
| Sets that were undone | Each master says how far it knows the log to be committed. A set before that point which isn't the committed one was undone, and is left out. So is a set if a log has entries of a later epoch in its place, or after it, without having the set: the master that was active then had everything that was committed |
| Fewer than a majority may have forgotten | In each of those sets |
| Power cuts | Sets are flushed, so an acknowledged change isn't lost with the last second. What was known to be committed is noted as well: the previous masters may be gone |
| `--trust-master-data` | Uses the newest set this master has. It doesn't create a new majority: with two of three masters permanently gone, the remaining master still can't be active. Use `sennit master promote` |

**A removed master** learns of its removal from the others, or from the log, and then waits to be added. Masters that know of the removal give it no promise, so it can't disturb them. If it is added again, it has a new number and catches up like a new master.

**Which masters a master talks to** comes from its configuration at first, and after that from its log. If its data is gone and its configuration is old, it asks the masters in the configuration, and learns from them who the others are. If the set says it is one of the masters, it recovers; if not, it waits to be added. Its own list counts only if nobody knows of a set. A new cluster is only begun when all masters in the list answer, have the same list, and have no data.

**What is refused, or can't be done:**

- With two masters, one of them dead, nothing can be written, and so the dead master can't be removed either. Start it, or use `sennit master promote` on the other.
- Moving a master to another address by editing files. Use `sennit master add NAME=NEW`, which tells the others. A master that moved is found if it can reach the others itself. To move several, move them one after the other.
- **A copy of a master's disk from when it was the only one** believes it still is, as its majority is itself. It first listens for two seconds for others that know better, but if they can't reach it, nobody tells it. Start such a copy with `--recover-master`.
- **A master that was there when the cluster began, and was away ever since,** has no data. Neither does a master that lost its disk and was started with the original list. If masters were added meanwhile, the two can't be told apart, so the master counts as one that has forgotten, and recovers. That only matters if another master loses its disk before recovery is complete. If the master is merely restarted before the first change, it has lost nothing and continues.
- After all machines lost power, a master that was catching up can have more of the log than any other. It stops, and must begin with an empty folder.

**How the other parts learn of a change.** Any master says who the masters are, whether it is active or not. Chunk servers, gateways and mounts ask the masters they know every 5 seconds, and whenever one doesn't answer as it should. Parts with a data folder keep the answer in `masters.json`. They only listen to their own cluster, or one rescued from it. The leader package is told how many masters there are, and to forget those that are gone.

**The active master stays active when others are added**, whichever master the leader package then chooses: a chosen master takes over only when it hasn't heard from an active one for a second.

### One master

One master is a majority of itself, and one chunk server can have buckets with one copy, so a cluster can begin on one machine and grow. That isn't treated as a fault: `sennit status` and the web UI say what there is only one of. A bucket created without a number of copies gets two, or one while the chunk servers are all on one machine. Use `sennit bucket set` to raise the number later, and repair creates the missing copies.

### If the chosen master can't work

If a master can't finish taking over, or can't commit, for 10 seconds, it withdraws from the election for a while so that another is chosen.

**A full disk** isn't a failure of the master. A master with a full disk neither votes nor leads until there is room, and another master leads instead. Each master says in its answers how much room it has. Once a majority has less than 256 MiB, the active master accepts no command that makes the metadata larger. Everything else, such as deleting, releasing locks, sessions and saving files' journals, continues with the remaining space. If even that is used up, nothing is acknowledged, and everything continues once there is room. A file `reserve` (32 MiB) is kept for this, as on chunk servers.

## Exactly once

A client that gets no answer can't know whether its write happened, so it asks again, perhaps at another master. Without precautions, "create only if absent" would then fail because of the client's own file.

Every S3, NFS and UI server opens a **session**, itself an entry in the log. Each request has the session and a number. The state keeps the answer to each request until the client says it has received it, so asking again returns the first answer. A session that isn't renewed for a minute is ended by an entry in the log, and requests from it are refused from then on. An old request that arrives late can't be applied a second time.

While a request has no answer yet, the answers to all later requests are kept as well. At most 100,000 are kept for each session: a client waits when that many requests came after one that is still open, and the masters refuse any beyond that. So no answer that is still needed is ever dropped.

## Files: real folders

The choice was between flat keys, as S3 has, and real folders, as NFS has. **Folders are real.** Each file, folder or link has a number (its inode), and a folder's entries map names to numbers.

- Renaming a folder of any size changes one entry, atomically, in one log entry. With flat keys, every file below it would change.
- An NFS file handle is the file's number, so it survives a rename and means the same on every NFS server.
- S3 keys become paths: `a/b/c.txt` is `c.txt` in folder `b` in folder `a`.

The price is on the S3 side. These keys are refused: keys with an empty, `.` or `..` part, keys with a part over 255 bytes, and `a` where `a/b` exists, as well as the other way around. Folders created only to hold an S3 object are marked, and removed when their last entry is deleted over S3, so they don't linger as they would on a disk.

Folder entries are stored in the order S3 wants (`a-b` before `a/`), so listing needs no sorting.

Renaming between buckets is refused on NFS (`EXDEV`), and `mv` then copies.

**Removing a folder at once** (`sennit remove`) takes its name away in one entry, and notes the folder. The active master then removes what is in it, up to 500 items in each entry, in the same way as `rm` would. So open files stay readable for their hour, and files with another name elsewhere stay. If a snapshot or clone still has to copy its list of files from such a folder, that is done first. A bucket with object lock refuses this, as locked files would have to be found before the folder loses its name.

### Names

Names are **case sensitive** and kept as they were given: `Photo.jpg` and `photo.jpg` are two files, through a mount, NFS and S3 alike. Names are compared byte for byte, so two ways of writing the same accented letter in Unicode are two names as well. A name has 1 to 255 bytes, without `/` and the zero byte. Any other byte is allowed, but S3 accepts only UTF-8.

macOS and Windows usually ignore case on their own disks. A project with names that differ only in case is fine here, but loses files when it is copied to such a disk.

### Several names, and special files

**A file can have several names** (hard links), in any folders of its bucket. Like every inode, the file's inode holds one name, and also a count of the others. The others are records under the file's number, so a file with very many names costs no more to change. When the name in the inode is removed, the first of the others takes its place. The file is deleted with its last name, and until then it counts once towards the bucket's size.

- S3 lists each name as an object with all of the content. Putting an object at one name replaces that name, and the others keep the content they had.
- `sennit clone` creates a separate file for each name, as `rsync -a` does. These files share the chunks.
- What a client remembers of a file is forgotten by the file's number, whatever name it was found by. A mount never replaces a file with several names in its own memory, only in the cluster: others would find the file by another name, or by number, without asking the mount.

**Pipes, sockets and device nodes** are kept with their numbers for the machines that mount them. S3 doesn't show them. Devices are for root only, also in `sennit clone`, and the mount is `nodev`.

A folder's link count is 1, as in btrfs, which means that the folders in it aren't counted.

### Old versions and locks

A bucket can keep the versions that S3 replaces and deletes. **The current version is an ordinary file in its folder, and older ones are outside the tree**, in records of their own by bucket, path and position, the newest first. So listings, mounts, snapshots, clones and `sennit send` neither see old versions nor pay for them, and a bucket that doesn't keep versions pays only for checking a field that was read anyway. The alternative, keeping all versions in the folder, would have made each of those skip them.

- **An older version keeps its inode and its pieces**, which still count as uses of their chunks. Nothing is copied. When an older version is deleted, it is handled like any removed file, and frees what nobody else uses.
- **A position is the log's time in nanoseconds**, or one more than the last position if that is later. So ids only go up, and every master assigns the same ones. A **delete marker** is a record without a file. When the newest marker or version is deleted, the next one gets its place in the folder back.
- **An id always means the same content.** A file loses its id when a mount changes it, and is then what S3 calls `null`. Changes made through mounts are never kept as versions: a version for each write would be of no use.
- **A lock is in the inode**, and the state itself enforces it, in the few places that every change of content and every removal passes through. No gateway is trusted with it. In a bucket with locks, a folder that isn't empty can't be renamed, as that would move locked files away from their keys without checking each one.
- **Whether a lock is over** is decided by the time in the log entry, which never goes back, and so the answer is the same on all masters.

### Lifecycle rules

A bucket's rules are a record of their own, and the active master goes through each bucket that has rules once a day. **What it puts in the log is what to check, and not what to delete.** Whether something is due is decided when the entry is applied, by the rules, files, locks and time at that moment. So it can't delete something that was changed in between, and applying an entry twice has no further effect. A mount that holds the folder in memory hands it over first, as for anybody else's change. An entry covers at most 100 items, so nobody waits long. When a day's work is done, this is noted with the rules; if a new active master repeats some of it, it finds nothing to do.

### Attributes

Each file, folder or link has uid, gid, mode, size, mtime, ctime, a version, S3 user metadata and content type. The version is the index of the log entry that last changed it, so it only goes up, and never repeats. The time of the last access is what somebody set, or else the time of the last change: reading doesn't change it.

- **NFS:** all attributes are real. New files belong to the user creating them, as stated by the client (AUTH_SYS). The **server** checks permissions. A Linux client doesn't do all the checks itself: when tested without server checks, any user could `chmod` another's file.
- **S3:** new files get the bucket's default modes, and belong to the owner of the folder they are put in. In a bucket with POSIX permissions they belong to the user instead, and the masters check that user by owner, group and mode in the same step as the change. `x-amz-meta-uid`, `-gid`, `-mode` and `-mtime`, the names `rclone` and `s3fs` use, set and show the real attributes.

### Chunks

Files are cut into pieces of a fixed size. The size is 1 MiB by default, and can be chosen when the cluster is created, or for a bucket when the bucket is created (`--chunk-size`). It is recorded with each file and never changes. A chunk is named by the SHA-256 of its content, so equal chunks are stored once, in any bucket. Each piece of a file is its own record, so changing part of a 100 GB file touches one record. A missing record is a hole and reads as zeros.

To change a larger part of a chunk, the client reads the chunk, changes it, and stores the result as a new chunk. The master swaps the record only if it still names the chunk that was read. If another NFS server changed it meanwhile, the change is applied again to the new content, so two servers writing different parts of one chunk both keep their changes.

**A small change is stored on its own, as a layer.** A database changes a few KB at a time and waits until each change is safe. Storing the whole chunk again for that sent and wrote 1 MiB for each copy. So a change of up to an eighth of a piece, where the piece is over 32 KiB, is stored as a small chunk, and the piece's record says "from here on, so many bytes are in that chunk". Several changes saved together share one small chunk of up to 64 KiB.

- Everything that applies to chunks applies to layers: copies on other machines before the change is acknowledged, checksums, repair, and removal when unused.
- **Nothing is read or compared to add a layer.** Changes go on top in the order of the log, so two machines changing the same piece don't get in each other's way, and the later change of a byte wins, as on a disk.
- Reading fetches only the chunks that are visible in the part that is read.
- **Layers are folded into one chunk again** by the client that writes them: immediately when a piece has 64 layers, or when they hold more than a whole piece, and otherwise when it has 8 or more and wasn't changed for 5 seconds. Changes made meanwhile stay on top, so nobody waits. The master accepts the fold only if nothing below the layers was replaced since they were read. A piece can have 256 layers at most; then writing waits for the fold.
- If the client dies before folding, the layers stay until the piece is next written. That makes reading the piece somewhat slower, and has no other effect.
- A chunk that several layers share is kept until the last of them is gone, so files changed at random take somewhat more space than their size.

**`sennit clone` of a whole folder is one entry in the log**, however much the folder contains, when root or a key asks, the destination is empty and in the same bucket, and nothing is excluded or shown one by one (`--exclude`, `--dry-run`, `-v`). The masters only note that the new folder is like the other. Its contents are created after that:

- **To everybody it is as if everything was copied at that moment.** When somebody first looks into such a folder, the active master fills that one folder before it answers. When somebody changes something in the source, or anywhere below it, the copies of the changed folder are filled first, so later changes never get into the copy.
- **The active master fills the rest automatically**, up to 200 files an entry, and a new active master continues where it was after a failover. `sennit status` shows how many folders are left.
- Mounts that hold folders in the source hand over what they created there before the clone is noted.
- Copying a folder that is still being filled works too, and so does deleting either the source or the copy.
- Until the copy is filled, the counts of files and bytes in the bucket are too low.

Mistakes in this would mix up versions silently, so it is tested against a model: see [testing.md](testing.md).

**In all other cases, `sennit clone` goes through the folders, with entries for metadata only.** One entry creates up to 200 files that name the same chunks, and up to eight such changes are requested at a time. The master counts how many files use a chunk, so the original can be changed or deleted without harm to the copy. Each file is copied as it is when the entry is applied, never half changed. Before that, a mount that holds one of the folders hands over what it created there. Files of more than 1,000 chunks are built like other large files. If the other bucket asks for more copies than a chunk has, or cuts its files into a different size, the content is read and stored again.

**Through a mount, the mount does the copying for the user who asks**, as an ordinary user has no cluster key. Users ask by `ioctl` on folders they have open, so the kernel says who they are and has checked that they can get there, also from a container. To show that a folder isn't mounted read-only for them, they first create a file in it. The mount then checks the mode of every file and folder as the kernel would, by the user, groups and capabilities of the process. It first saves everything that was written through it, as some of that isn't in the cluster yet.

- **What the mount checked must still be true when the copy is made.** For users other than root, each request to the masters says which owner, group and mode the folder had, which version the file had, and which file is to be replaced. The master refuses the request if any of that has changed.
- **Other mounts inside the folders** are looked up in the caller's list of mounts, and the copy is refused if there are any that aren't excluded: the SennitFS mount itself knows nothing of them. The copy is also refused if the mounts that the two folders are on aren't in that list, as after a `chroot` elsewhere with the folder still open: the mounts inside would then be missing from the list too.
- **Nobody can hold it up.** A copy never waits for its output to be read. A user has at most two copies running and eight open, all users together four running, and root has four of its own. Paths longer than 4,096 bytes and, for users, folders of over a million files are refused. A copy ends when the program that asked for it ends.
- **Not checked:** rules of SELinux or AppArmor about single files below the folder. POSIX ACLs don't exist here.

Large files are built out of sight in batches and then given their name in one entry, so a half-written upload is never seen. A batch has up to 16 chunks. All uploads through one process share 128 MiB for data that isn't stored yet, in addition to a chunk or two for each upload. When that is used up, an upload sends one small batch at a time, and none waits for another.

### Locks across NFS servers

Byte-range locks, of NFSv4 and mounts, are kept by the masters, in the log, by file number and session. All NFS servers and mounts see the same locks, and the locks survive a failover. A client that waits for a lock asks again after 2 ms, then less often, up to every 0.1 s, so locks aren't given first come, first served. When an NFS server dies, its session ends within a minute and its locks are released. Writes from it are refused afterwards, so it can't continue writing under a lock it has lost. NFSv3 locks (NLM) aren't supported: mount with v4.0, or `nolock`. Over NFS, a user who may neither read nor write a file, and doesn't own it, can't lock it.

**A mount keeps the locks of a file it uses often.** SQLite takes about six locks for each change, and each took two round trips. So from the second lock of a file within 2 s on, a mount asks to keep that file's locks. The masters grant this when no other session has any locks on the file, and record only that, in the log. From then on the mount grants the locks itself.

- When another client wants a lock on the file, or asks who has one, the master first has the mount give the locks back. The mount saves what was written to the file and tells the masters which locks are taken. For the next 5 s it asks the masters for each lock.
- **The mount grants no locks without a lease** (the same one-second lease that names and attributes need, below), nor before it has asked a new master whether it still keeps them.
- The locks belong to the mount's session, as locks always did. When the session ends, anyone who wants a lock on such a file waits until that one mount knows, or has no lease any more. Writes under a lost lock are refused as before.
- If the answer to the mount's request is lost, it asks again before it says anything about that file's locks.
- **What it costs:** if the mount dies, others wait until its session ends (up to a minute) for a lock on a file whose locks it kept, even if none was taken there. Nobody else knows whether one was.

The mount gives the locks back when none was taken for `--keep-locks` (10 s, or `SENNIT_MOUNT_KEEP_LOCKS`). With 0, the masters grant each lock. NFS servers don't keep any.

In NFSv4 a client can also open a file and deny others to read or write it (share reservations). **Such an open is refused** (`NFS4ERR_NOTSUPP`): one NFS server can't make the others respect it, and there is no way to open the file and report that it isn't enforced. The clients of Linux and macOS don't ask for it; those of Windows would.

## Keeping metadata in memory

Asking the master for every name and attribute made small files slow. So gateways keep names and attributes in memory, for as long as they are in contact with the active master. **No master ever waits for a gateway to hear of a change:** with a thousand gateways, each change would take as long as the slowest.

- A gateway has a one-second **lease** from the active master, which is renewed continuously. The master answers a renewal immediately when there is something to report, and otherwise after 0.4 s. That has to be well below half the lease, as a lease counts from the request: the next answer then comes 0.2 s before the lease ends. So an idle gateway costs two or three small requests a second.
- The master tells the gateway of every change that others make, and continues without waiting. A change is acknowledged once a majority of masters has it. So **for a moment another gateway can still show the state from before the change**: on a quiet cluster, for as long as a message takes. The gateway that made the change sees it immediately.
- With many gateways, each is told of several changes together, at most every 0.1 ms for each gateway there is, and never less often than every 0.1 s: with 100 gateways, every 10 ms. So telling up to a thousand gateways takes the master 10,000 answers a second at most.
- **Each gateway must make sure that it is still being told of changes.** Without a lease it uses nothing from memory. The lease ends a second after the last request that was answered, so this also works when a cable was pulled and nothing reports it.
- **Where that moment would do harm, the answer itself contains the news**: everything the gateway hasn't confirmed that it heard. That is so when the gateway gets a lock, when it may hold a folder (below), and when a change was refused, as the gateway may have relied on something old. So whoever gets a lock sees everything that was written under it before.
- **Changes are checked by the masters**, not against what a gateway remembers. If two gateways create the same name, one wins, and content is replaced only where it is still what the writer saw.
- For a gateway that is more than 100,000 keys behind, the list of what it hasn't heard is replaced by a single instruction: forget everything.
- A new active master answers nobody until all leases given before are over (1.1 s), as a gateway may hold folders and grant locks under one. That is a fixed time, and not a wait for anybody.

**Two things exist only on one gateway,** and anyone who wants them waits for that gateway, for as long as its lease lasts (1.1 s) and no longer: files it created in a folder it holds and hasn't saved yet, and the locks of a file that it keeps. Nobody else waits.

After a new master has taken over, it knows each gateway by another number. A change that is on its way is sent again with the new number. Under the old number the master would take the change for somebody else's, and ask the gateway to give up the very folder it is saving to.

What is kept in memory depends on when it was last used, and on about how much memory it takes:

- Up to `meta_cache_min_mb` (256) everything stays, however old.
- Between that and `meta_cache_max_mb` (512), entries that weren't used for `meta_cache_age` (30 minutes) are dropped, the oldest first. So what a backup read through is soon dropped.
- The maximum is never exceeded: entries that weren't used for the longest time make room.

These settings are in the `[nfs]` section, and are `--meta-cache-min-mb` and so on for a mount.

So a gateway that hangs holds up nobody, and after a second it uses nothing from memory.

**What not waiting gains.** Three masters on one machine, and clients with a folder in memory where another client changes files ([`test/clients`](../test/clients/main.go)):

| Clients | Changes a second, one at a time (higher is better) | before, when masters waited for all | All have heard after (lower is better) | before |
|---|---|---|---|---|
| 16 | 7,216 | 1,957 | 1.3 ms | 1.4 ms |
| 100 | 7,106 | 485 | 2.4 ms | 3.6 ms |
| 1,000 | 5,216 | 53 | 41 ms | 16 ms |

With one of 16 clients hanging, the longest change took 9 ms, compared with 1.1 s before.

**The kernel of a machine with a mount** keeps names and attributes too, and then the mount isn't even asked. In a virtual machine, an `rsync` of 60,000 files in 2,400 folders with nothing to copy took 0.15 s that way and 1.5 s without. With 123,000 files in 19,000 folders it took 2.0 s and 6.0 s: most of the remaining time goes to folders' names.

- The kernel may keep a file's name and attributes for 10 minutes, but only if the mount has them in memory as well. So the mount knows what to make the kernel forget: what another machine changed, a few ms later; a folder that another mount takes; what no longer has room in memory; and **everything once contact with the masters is lost**.
- Of a folder with more than 2,000 names, the mount and the NFS server fetch the next 2,000 while the program reads the ones before. Such a page is used only if everything in it is still as the client knows it, and never by a listing that began after it was fetched.
- The kernel keeps folder listings as well, and uses a listing again while the folder's version is the one it had when the listing was begun.
- The kernel is told to forget a name twice, a second apart, as an answer that was on its way the first time could bring the old one back.
- After the masters have granted a lock, the kernel has been told everything there was to tell before the program continues.
- The kernel remembers for only a second that a name doesn't exist, and the same goes for folder names. Making it forget a folder's name would take the folder away from programs that are in it.
- If the mount's process hangs, nothing can tell the kernel, and files can look unchanged for up to those 10 minutes. Opening a file waits for the mount.

**Where the content of small files is stored** is remembered as well, and belongs to one version of a file: when the version changes, the location isn't used any more. From the second file read in a folder on, the client asks about up to 16 others there in the same request.

**Content** is kept by its hash (128 MB, `--content-cache-mb`, or `content_cache_mb` in `[s3]` and `[nfs]`), so it can't be out of date: changed content has another hash. Content that wasn't used for 30 minutes is dropped. The kernel's own cache of a mount is dropped for files that another machine changed. How chunks are read is described [below](#reading).

## The mount

`sennit mount` talks to masters and chunk servers directly. The kernel checks permissions. `flock` and `fcntl` locks work between machines.

**Creating many small files** is what the mount is best at. A mount that fills a folder **holds** it: nobody else has anything of the folder in memory then. The mount creates new files there in its own memory, with their writes, renames and attributes, and saves each file complete and in one change about 10 ms after it is closed. If anybody else, over S3, NFS or another mount, asks for anything in that folder, the master first has the mount hand over everything it created. So all others see files as soon as they are closed, and never half of one.

**A file that replaces another** is renamed over it in memory too, as rsync does with a new version. The old file stays unchanged in the cluster until the new one is saved, and one change then does both. So whoever looks, also after this machine crashed, finds the old file or the new one, each whole. A large file is saved in steps under a name of its own (`.NAME.new-NUMBER`) and renamed at the end; after a crash that file can be left over. If another machine replaced the same file while this one was cut off, both are kept.

A folder is held after three files were created or removed in it within ten seconds. When that went well with the last four folders, as when a program goes through a whole tree, the next folder is held before its first file. This stops when others want one of the folders back.

**New folders in a held folder are created in memory too**, and saved about 10 ms later. Copying tools create folders one after another, and waiting for the masters each time took up most of the time of an rsync. Three rules keep this safe:

- A folder is saved before anything in it, and after its parent folder.
- It is saved with a hold on it. So whoever finds the folder must still wait for its contents. If the mount can't get the hold, as when a master dies at that moment, the parent folder isn't handed over until everything in the new folder is saved.
- If another machine created the same name while this one was cut off, the folder is kept as `NAME.conflict-NUMBER`, with its contents.

**A folder's time of change stays as it was first shown.** When something is created or removed in a held folder, the mount shows the time of that at once. What is saved a moment later takes this time along, and the masters use it instead of their own. Otherwise the time would move a few milliseconds when the change is saved, and a tool like rsync, which checks a folder's time once at the end, could find it right just before it moved. If several changes are saved out of order, the latest time counts, and each change that is saved shows a later time than the one before, also when the clocks of the mount and the master differ and when others change the folder over S3, NFS or another mount. A time that somebody set to be in the future is replaced at the next change. The masters recognise such a time because it is later than the folder's ctime, so a folder's ctime is never earlier than a change that a mount reported. Masters do this from version 0.12 on, once the whole cluster has it.

A file that is created and deleted again, or moved to another folder, before it was saved is an exception. If nothing else in the folder is waiting to be saved, the folder goes back to the time it had before, as its contents in the cluster never changed. Keeping the time in between would need a request to the masters for each short-lived temporary file.

**The change time (ctime) of a file or a new folder stays as it was first shown too.** What a mount saves takes along the time it has shown, and the masters use it. Otherwise it would move by about 11 ms, and programs such as git, which compare it, would take the file for changed. If the clock of the mount is behind, the file still gets a later time than it had before. Masters do this from version 0.13 on, once the whole cluster has it.

**Files and folders are removed in memory too**, in a folder that is held. The names go to the masters a moment later, up to 500 in one change, one change after another and in the order they were removed in. So a folder is removed after its contents. While a program removes a tree, the folders it comes to next are held ahead, 16 at once. These rules keep removal safe:

- Whoever asks for the folder waits until everything removed in it is gone in the cluster. So nobody sees a file after it was removed.
- `fsync` of the folder waits for this as well. If the machine dies before the removals are saved, the last few milliseconds of removals are undone.
- A machine that was cut off for longer than its lease removes a file only in the version it saw, and a folder only if it is empty. What others wrote meanwhile stays, and this is logged.
- A name that was just removed can be used again once the removal is saved.

Over NFS and S3, and with `--sync`, each removal waits for the masters.

A mount gives a folder back when it wasn't used for 2 minutes, or for 10 seconds when the mount holds more than 25,000 folders.

What this means for files and folders that aren't saved yet:

- `fsync` of a file, or of its folder, returns only once it is saved, along with all folders above it.
- **If the machine with the mount dies, new files and folders of the last moment may be missing:** about 10 ms, and up to about 0.3 s while a program creates them faster than the cluster stores them. Once a closed file has waited for 0.1 s, creating another waits too. With a local disk it is up to 30 seconds. If a master or chunk server dies, nothing is missing.
- With `--sync`, closing a file always waits until the cluster has it. That is slower.
- If the machine is cut off for over a second, it can't be asked. Others then continue without it. If somebody creates a file of the same name in that time, both are kept, one as `NAME.conflict-NUMBER`, and this is logged.

### Content kept on a disk

With `--disk-cache FOLDER=SIZE`, a mount or gateway also keeps chunks on a disk of its own machine, each in a file named by the hash of its content. Three things follow from that name. A cached chunk is never out of date. Everything read from the cache is checked, so nothing has to be flushed, and a chunk that a power failure damaged is removed when it is found. And any number of processes can use one folder without knowing of each other: they rename files into place, and never change them.

No process knows how full the cache is in total. The files are spread evenly over 64 folders by their hashes, and each folder may have a 64th of the size. A process that has written to a folder for a while checks it. Once the folder is 15/16 full, the process removes the chunks that weren't used for longest until it is 7/8 full. The time of a file is that of its last use, to 5 minutes, so that reading writes little.

Reading looks in memory, then on the disk, then asks a chunk server. Writing puts a chunk on the disk after the cluster has it. Nobody waits for that: if more than 32 MB is waiting to be written, chunks are left out.

A mount has a key of its own, which can be limited to some buckets: see [Keys](#keys). Within those buckets it can do anything, whoever the files belong to, as the machine with the mount checks the users. If you don't trust a machine's root that far, give the machine NFS or S3 access instead.

## Chunks: placing, keeping, deleting

### On the disk

Chunks are added to the end of **packs**, files of up to 512 MiB. Everything that arrives at about the same time is written together. Each record has the chunk's name, stamps and checksums, so **the index can be rebuilt from the packs alone**, and it is, if it is missing or damaged. A damaged place costs the chunks it is in and no others.

**The index never reaches the disk before the packs do.** It has no log of its own, and is written out once about 32 MB have changed; the pack is flushed right before that. So after a power cut the index can only lack something, which is then read from the packs. If the index were ahead, it would list chunks that don't exist, and forget the old place of a chunk that was being moved. If a disk loses data that it said it had flushed, the chunk server still notices at the next start: the index notes how far into the packs it goes. If a pack ends before that, all chunks that are missing are removed from the index.

Deleting only makes a note. When enough of a pack is garbage, the chunks still in use are copied to the current pack and flushed, and then the old pack is deleted. This happens automatically.

### Compression

Mounts and gateways compress each chunk with **S2**, a faster successor of Snappy, before they send it. That happens once for all copies. So the network, the disks and the copies between chunk servers all use the smaller version, and chunk servers never compress anything.

- **A chunk that doesn't get at least a sixteenth smaller is stored uncompressed.** S2 detects this itself: it takes longer steps while it finds nothing, and gets through 1 MB of a photo or an archive in about 0.1 ms.
- **Each 16 KiB block is compressed separately**, so that a part can be read without unpacking the rest. In tests that made chunks about 5 to 9% larger than with 64 KiB, the size used until the end of 2026; those chunks can still be read. Put together, the blocks are still one block of S2, so nothing about how chunks are stored changed. In chunks stored before 0.3.0, any part can refer to what came before, so the whole chunk is unpacked to read a part.
- **A chunk's name is the hash of its content before compression.** So the same content is the same chunk, whether it was compressed or not. The content is checked against the name where it is stored, where it is read, and by the regular scan of all chunks.
- `compression = "off"` in `[s3]` or `[nfs]`, or `--compression off` for a mount, turns compression off for everything written there from then on. All parts read both kinds.
- Existing chunks stay as they are until they are written again.

### Writing

1. The gateway chooses chunk servers on different machines for each chunk, by advice that the active master gave with a dated **ticket**. For small files that saves asking each time. If the gateway thinks a chunk is stored already, it says so instead of sending it.
2. It sends each chunk to all of the chosen servers: as many as the bucket's write copies, which can be fewer than its copies. Each server stores the chunk, and answers with a receipt: its disk, and a **stamp**, a random number for this one copy. A chunk of more than 64 KB is sent to the first server, which passes it on to the next while storing it, so the network of the gateway's machine carries it once. A chunk server on the gateway's own machine is always sent to directly.
3. If a server fails, the gateway asks for another. With fewer machines than the bucket's **write copies**, the write **fails**.
4. The gateway sends the metadata change with the receipts. The change is checked in the log, in order with everything else: enough copies on different machines, none being deleted, ticket not expired. Otherwise the change is refused, also when a chunk said to be stored isn't, and the chunk is uploaded again.

**A file that a mount keeps changing in small synced steps gets a journal** on the chunk servers. A step is then safe after one round trip, without the masters: see [journals.md](journals.md). The masters have metadata only, never the content of files.

**Copies beyond the write copies** are created after that. As the active master applies the change, it notes each chunk that is on enough machines for the write, but on too few for the bucket. It tells other chunk servers to fetch those chunks from the servers that have them, 32 at once. They fetch from the machine that wrote the chunks only as a last choice, as that machine's link is already busy sending. The master knows that machine by the address the change came from, which isn't kept. Many copies are recorded in one entry. Fetching them goes before the chunk servers' other background work, and isn't limited by `repair_mbps`, as the time with fewer copies should be short. A copy that fails is tried again for about 15 seconds.

The note is only in the active master's memory. If that master dies, or more than 500,000 chunks are waiting, the scan of all chunks finds them, as it finds any chunk with too few copies. A new active master starts with such a scan. If a machine is down, its copy goes to another machine. If there is no other, the copy is created when the machine comes back.

In the log, a bucket without write copies needs all of its copies.

Chunks are never changed in place.

### Reading

**A copy on the same machine is read first**, as that uses none of the network. A client recognises such a copy by its address, which is one of the machine's own. Otherwise a copy is chosen at random. If a copy can't be read or is wrong, the next one is read. If a server takes more than 3 seconds, as one with a disk that hangs, another is asked as well and the first answer is used. For the next 30 seconds the slow server is asked last.

**Data that is read in order is fetched ahead**: up to 16 MiB or 16 chunks, whichever is more, 32 chunks at once, and never more than a quarter of `content_cache_mb`. A file can be read in order at up to 8 places at a time.

**Data that is read at random is fetched in blocks of 4 KiB**, and only the blocks that are asked for. So a database that reads 4 KB gets about 4.1 KB in one round trip, not 1 MiB. Whole chunks are fetched

- when at least half of one is asked for, or it has 16 KiB or less;
- once 256 KiB, or a chunk if that is less, were read in order;
- for files of up to 64 KiB.

The same applies to small ranges of an object over S3, if it has more than 16 KiB.

**A block is checked too, at both ends.** A chunk's name says whether all of the chunk is right, and nothing about a part. So the chunk server calculates a checksum (CRC-32C) of each block in memory once it has checked the whole chunk against its name: when the chunk is stored if it has 256 KB or more, and otherwise the first time a part is asked for. After that the server reads only the blocks, checks them, and sends the checksums along, for the client to check again. The chunk's name and the block's number go into each checksum, so a block from somewhere else is noticed.

- If a block is wrong, the whole chunk is read and checked. If the chunk is damaged, the client is told, reads another copy, and reports this one.
- The checksums take about 1.3 KB for a chunk of 1 MiB. Up to 64 MB of them are kept for each disk (`sums_mb` in `[chunks]`), which is enough for about 50 GB. For random reads beyond that, the chunk server reads whole chunks from its disk more often, though it doesn't send them whole over the network. The checksums aren't stored, so after a restart they are calculated again, when a part is first asked for.
- A client relies on the chunk server for what a block's checksum is. When it gets a whole chunk, it relies on nobody.
- With a disk cache, a chunk of which 8 parts were read is fetched whole, as that cache has only whole chunks.

**Small files are fetched ahead** when a program reads the files of a folder in the order they were listed in: up to 64 files, including files in the folders listed after that one. The master is asked where the content is for up to 17 files at once. This is tracked for each folder, so several programs, or one with several threads, can each read in a different folder.

### Where chunk locations live

Chunk locations are in the log, not only in the chunk servers' reports. So a new active master knows immediately where everything is, and "are there enough copies left?" is decided in one order rather than from what one master believes. The cost is a log entry for each batch of repairs. Reports are used to correct the records: when a chunk server starts, it lists the copies it has. If copies are missing that it should have, it is asked about them again by stamp; then they are removed from the records and repaired. Copies that no record mentions are leftovers.

A disk can have a limit. It stops accepting chunks a little below that (512 MiB, or a tenth of the limit if that is less), so that compacting, which writes before it deletes, has room as well. Journals and the masters' copies count towards the limit too.

**A full disk** is one with less than `min_free_mb` left. That room is kept so that deleting can still work, as deleting needs room itself: for its note in the index, and for the packs that compacting writes. Something else can fill the disk to the last byte, so there are more safeguards:

- A file `reserve` (up to 16 MiB) is given up when there is no other room, and created again afterwards. Only deleting and compacting get its space. `reserve-start` (2 MiB) is for opening the index after a restart.
- With no room at all, the index's files wait for some instead of failing, as Pebble ends the process when it can't write. Existing data can be read meanwhile.
- When a disk is nearly full, compacting begins as soon as something was deleted, also in packs of which little is unused, and the master looks for unused chunks about every minute instead of every 10. The waits before something is deleted don't change: they are there for messages that arrive late, and those don't arrive sooner on a full disk.
- Journals leave the same room free as chunks, including journals that already exist. A change that finds no room is refused, and the mount saves the file through the masters instead. If there is no room for that either, the program is told so. Changes that the program was told are safe stay in the journal until there is room to put them in the file.
- The master chooses only servers with room. If too few servers have room, but enough servers are there, the answer is "full" and not "unavailable", so clients don't wait. Clients that get this answer save what they write immediately, and create no files in memory and no journals, as programs must be told of the lack of room and not find out later.
- A lack of room never makes an unlock fail. If data written under the lock can't be saved, others get the lock only once it is saved, including others on the same mount.

A disk is known by a number written on it, so a replaced disk is a new one, and its old copies are missing. A chunk server remembers which disk was where. If it finds an empty folder instead, it doesn't use it, as most likely the disk isn't mounted. `--accept-new-disks` says that the disk was replaced.

After every start of a chunk server, its copies are compared with the records once. Until then they don't count as "already stored", as a power loss may have taken some. If a chunk is stored again on a machine that has it, the record takes the new copy and the old one is condemned, because only the new copy is known to be there.

On a chunk server, the disk is chosen by the chunk's hash, with a chance in proportion to free space, so the same chunk goes to the same disk.

### Repair

The active master goes through all chunks steadily, and checks the affected chunks immediately when a server or disk fails.

- **Too few copies:** a server or disk missing for less than the wait (5 minutes by default) is left alone, as most come back. After that, another machine is told to fetch a copy from a machine that has it and to check its hash, and the new copy is recorded.
- **A server that was restarted** counts as having its copies. Each round compares the records with what the disks list before it decides anything, so missing copies are created again, and nothing else is copied. Only writes don't rely on the server's copies until all of them were compared.
- **Too many copies:** this happens when a server returns after repair, or a target is lowered. The copies to be kept are **read and checked first**. Then the surplus copy is condemned.
- **Damaged copies:** every read is checked by the reader, a whole chunk against its name and a part against its checksums. A damaged copy is reported, checked, replaced from a good one, and only then removed. If it is the last copy, it is kept and reported.

A new active master counts servers as missing only from when it took over, so a failover doesn't trigger repairs.

Repair and scrubbing have limits on bytes per second and on how many run at once, and slow down further while clients are busy.

### Rebalancing and draining

A new disk or server is empty, and a disk whose limit was lowered is too full. The active master moves chunks until every disk is about equally full for its size, and then stops. A disk's size is its limit where it has one.

**When it starts and stops.** Rebalancing begins once a disk is more than `balance_percent` (5) points from the average fill, and continues until none is further away than 2 fifths of that, 2 points. A copy moves only if the target disk is not fuller afterwards than the disk the copy left. So every move brings the disks closer together and moving ends, however old the numbers are. Where the machines don't allow more, as with 3 machines and 3 copies, it stops there.

**On request.** `sennit server balance` makes the active master begin immediately, with a tenth of those limits: until all disks are within 0.2 points, or no chunk is left that a move would help. It works with `no_balance` too. Only the active master's memory holds the request, so if that master fails, ask again. `--stop` ends it.

**How a copy moves.** A chunk server fetches the copy, flushes it to the disk, and reads it back. The master records it. Only then is the old copy condemned, after the other copies that stay were read, as for any surplus copy. So a chunk has one copy more than it needs for a moment, never one fewer. Between disks of one machine, a record has one copy for both, so the entry that records the new copy condemns the old one. Up to 256 moves, or 64 MiB, are flushed, read back and recorded together: with a flush for each, small chunks moved at only a few MB/s on consumer SSDs. A normal write needs no flush, as its copies on other machines are new too and its file was just saved. A move removes an old copy that is safely on a disk, and without a flush a power failure of all machines could lose a file that was saved long ago.

**Copies on their way are counted.** A condemned copy takes up space until `delete_wait` is over, so it is counted as gone already, and a new copy is counted as arrived before its server says so. The records hold a figure for how much that is on each disk: adding it up takes seconds after a large bucket was deleted, and a new plan is made every 5 seconds. Without this, the same data would be moved again and again while the source still looked full.

**Rebalancing gives way to other work.** It has a rate of its own (`balance_mbps`, 50), waits a little for repair and for the copies of data that was just written, and chunk servers let clients go first. Nothing moves while a chunk server is down or restarting. If a copy couldn't be created on a disk, because the disk is full or failing, the disk is left alone for 30 s, or until its server is restarted. `no_balance` switches rebalancing off, and so does `sennit maintenance on` until somebody ends the maintenance. Maintenance is a mark in the metadata, so the next master respects it. During maintenance, missing servers and disks count as away for a moment, however long it is, so repair doesn't copy for them. Only the saving of files from their journals continues without them after the usual wait.

**If the master fails** in the middle of a move, it leaves a chunk with a surplus copy, or a copy that no record has. The next master removes a surplus copy from the fullest disk, and a copy without a record after the usual wait.

**Draining** empties a server (`sennit server drain NAME`) or one disk (`sennit server drain NAME FOLDER`), and asks for confirmation first unless `--yes` is given. The server or disk gets no new chunks. A server's chunks are copied to other machines, as for a server that is lost. A disk's chunks are moved, to another disk of the same machine if that is the best place there is, at the repair rate, also with `no_balance`. `status` shows how many chunks are left, then that all are copied elsewhere and are only being deleted here, and then that the server or disk is empty and safe to remove. The copies on a server being drained count until there are others, so its chunks aren't reported as having too few. Once a chunk has its copies elsewhere, the next round starts as soon as the current one ends, and deletes what is left. `server undrain` cancels the drain. Chunks that have nowhere to go stay: with 3 machines and 3 copies a whole server can't be drained, and neither can a machine's only disk.

Where a copy may go, and which of several is in the worst place, are decided in one file, `internal/master/where.go`, for writing, repair and rebalancing alike, and for buckets with rules in `internal/master/fit.go`.

### Rules by tags

**One function decides** whether copies are where they belong: `Demand.Fit` in `internal/meta/place.go`. It matches the copies a rule asks for with the disks there are, each on a different machine, so that as many as possible are in the right place (bipartite matching). Writing, repair, removing, rebalancing and draining all use this function. A chunk that several buckets use must suit each of them.

- **Being safe comes before being in the right place.** The log only accepts a change, or gives a copy up, if there are enough copies on as many machines as possible. Tags aren't part of that check. So a wrong tag or rule can move data, but not lose it.
- **How many machines are possible** follows from all disks that are registered, up or not. With 3 copies for `ssd` and SSDs in 2 machines the number is 2, and the third copy goes on another SSD of one of them. A machine that is down still counts, so copies aren't put together on one machine because of a restart.
- **Copies in the wrong place** are found by the scan of all chunks. A change of tags or rules starts a scan. Such copies are moved as in rebalancing, at `balance_mbps`, also with `no_balance`: the new copy is flushed, read back and recorded before the old one is condemned.
- **Rebalancing** looks at the disks of each rule separately: full SSDs and empty HDDs don't count as uneven if nothing may move between them. Chunks without a rule are rebalanced as before.
- A disk being drained is emptied within the rule. If there is no room there, a copy goes anywhere, and moves back later.

### Archiving

A chunk's record says, for each bucket that uses the chunk, when a file there was last written with it, by the log's clock. A bucket with a rule for archiving asks for other places once that is long enough ago. Nothing is recorded when the time comes: every scan of all chunks finds the chunks that are due, and moves them like any that are in the wrong place, at `balance_mbps`.

Clones take the time over from their source, and so does a chunk that small changes were combined in. Writing the same content again sets the time, as does `sennit promote`, which also has the chunks moved immediately.

Earlier, chunk servers noted reads, and chunks that were read came back automatically. That took memory on each server, a daily backup kept everything in use, and nobody could tell where a file was.

### Deleting

This is where deduplication is dangerous: an unused chunk can be wanted again just as it is being deleted. Nothing is deleted without first being **condemned** in the log.

1. Each chunk's record counts its uses, by bucket. The number of copies it needs is the highest target among buckets using it.
2. At zero uses the chunk waits (10 minutes by default, `unused_time`). A new use in that time takes it back.
3. Then an entry condemns its copies, by stamp. When that entry is applied, the uses are checked again: any use that came first in the log stops it. Any use that comes later is refused, and the client must upload the chunk.
4. After another wait (10 minutes, `delete_wait`), chunk servers delete the copies with exactly those stamps.

So the space of a file that was overwritten can be used again after 20 to 30 minutes. A deleted file stays readable for another hour, for programs that have it open elsewhere (`removed_time`). The waits are for the cases the counts can't cover: after a power cut on all masters, the last second of the log can be gone, and the metadata can again refer to chunks that were just given up. **Metadata restored from a copy older than these waits can refer to chunks that are gone.** If you keep daily copies to restore from, set `unused_time` to more than a day.

These times are kept in the metadata, so all masters judge alike. A master that becomes active sets them to the values in its configuration. So to change them, give all masters the same values and restart the masters, one after another.

A chunk uploaded again gets a new stamp, even where the old copy still exists, so a delete order for the old stamp can't touch it.

Surplus copies are deleted in the same way, and the check when the entry is applied is that enough other copies remain that aren't condemned. Leftovers from abandoned uploads are condemned after 24 hours, far longer than a ticket lasts (1 hour), so an upload still on its way is never treated as a leftover.

Chunk servers also keep the highest epoch they have seen, and refuse orders from a lower one. That is a second barrier: an old master can't condemn anything to begin with.

Times come from the active master and are kept in the log, where they only go forward. A clock that jumps ahead expires tickets along with everything else, so uploads are retried rather than lost.

## Users: on the masters

Users, and which buckets they may read or write, are in the same log. There were two other choices. One was each S3 server's configuration, which must be kept the same by hand and can't be changed immediately. The other was gossip's `kv`, where a removed user could come back by a merge. With the log, creating a user with access to a bucket is one change, and it survives failover.

Secrets are stored encrypted (AES-256-GCM) with a key derived from the cluster key, so a copy of a master's disk doesn't reveal them, unless it has the cluster key too. S3 servers never get the secret: the master gives them the signing key for one user, one day and one region, which is all they need to check a signature. They keep it for 30 seconds, so a removed user can continue for that long.

**A user is one record for all kinds of access**: S3 keys, buckets, access to the web UI, and a token, found by the user's access key. So there is one place to look at and one to delete.

**A bucket's policy is kept by the masters as text, and S3 servers enforce it**, asking for it again after 5 seconds. The masters can't enforce it: they see an S3 server's requests, and not the address or the header that a condition is about. So a policy guards against S3 clients, but an S3 server itself could ignore it, as it could ignore the rights of users. What nobody may bypass, the locks, is in the masters. If a server doesn't understand a policy, because a newer server accepted it, the server lets nobody in. The masters don't check the text either; otherwise a new version that knows more would make their states differ.

**Passwords for the web UI** are hashed by the active master (Argon2id with 64 MiB of memory, 3 passes and 4 threads, a salt each), and only the hash gets into the log. Up to version 0.12 it was PBKDF2. Such a hash is replaced when its user next signs in, once all masters and chunk servers run 0.13. Nobody is signed out by this. The master compares passwords too, two at a time, so no web UI server ever has a hash. Web UI servers limit wrong passwords: 5 a minute from one address, 50 from all.

**A login is a signed cookie** with the user's access key and the time when the password was set. The cookie doesn't say what the user may do: a web UI server asks the masters, and keeps the answer for 2 seconds. So reduced rights, a new password or a deleted user take effect immediately for users who are already signed in. While no master answers, those who are signed in can still look at what is known.

**Read only is enforced on the web UI server**, for every request that isn't a `GET` and in one place, so a new page can't forget it. The page hides the buttons as well.

**A token is a key** as in the next section, with the roles `mount` and `nfs`, and also `admin` if the user has control when the token is created. When control is taken away from the user, the token ends, as its certificate can't be changed. Its record names the user in place of buckets, and the masters read the user's buckets when either changes. So nothing must be kept the same by hand. A token with control is still limited to the user's buckets for files. That guards against mistakes, not against the token's holder, who could create a user with more rights.

## Between the parts

All parts use mutual TLS 1.3, and each side shows a certificate from the cluster's authority. This proves that both ends belong to the cluster, says which part each is, and encrypts the traffic.

Gossip is encrypted with a key derived from the cluster key, so only parts that have the cluster key join it: masters, and others that were given it. The election is among masters. Nothing else depends on gossip. Masters know of parts with keys of their own from their requests: chunk servers say hello, and gateways and mounts keep a session.

### Keys

**The cluster key** is one 32-byte secret, the root of all others. The authority's key (ed25519) is derived from it, and so are the keys for S3 secrets, copies of the metadata and gossip. Masters need it. Anyone with it can do anything.

**Every other part has a key of its own**: a private key created where `sennit key create` runs, and a certificate for it with an id, a name and roles. Only the public key is sent. The active master signs it and notes the name, roles and buckets in the log.

**Rights are in the masters' records, not in the certificate**, so they change immediately and without a new file. A certificate only proves who somebody is. It lasts forever, but is worth nothing without a record.

**The version** can't be in a certificate that is stored. So a part creates a second certificate each time it starts, for the same key and signed by itself, with the version in it. The other side looks at the version first, and refuses a version it can't work with and gives the reason, as before.

Who may ask for what is in two tables, and anything that isn't in them is refused:

- **By path** (`internal/wire/access.go`), before anything of a request is read. Only masters may use the log, delete, verify, copy and list chunks, or have a master take over. A chunk server may say hello, only under the name in its key, and read others' chunks.
- **By command and query** (`internal/meta/access.go`), on the active master: which roles, and for a key limited to some buckets, how to find the buckets the request is about. A test fails if a command or query has no entry.

**A key limited to some buckets** is checked on the active master before a command goes to the log, from memory and the state there. No request needs an extra round trip. It does no harm that the state can change before the command is carried out: a file never changes its bucket, and no file number is used twice.

- A bucket that the key has no right to is answered as if it didn't exist, and so are files in it.
- A key for reading only can change nothing at all, times included, and take **no locks**. Reading needs none.
- A request that names two places needs the right to both: to read the source, and to write the target.
- Sessions, locks and watchers belong to the key that opened them. Another key can't continue or end them.
- A watcher is told of changes in its own buckets only. Where the bucket can't be found out, because it is gone, the watcher is told to forget everything.
- New files get only numbers that were given to the same key. Otherwise the key could take another key's number first.
- **An S3 server** gets the signing key only of users who can do no more than its own key. A signing key can be used to sign as well as to check, so its holder can pose as that user at another S3 server for a day.

**Receipts.** A gateway stores chunks and then tells the master where they are. A forged receipt would take the place of the record of a real copy, which would then be deleted, also for other buckets with the same content. So chunk servers sign receipts with a key that only they and the masters have. The active master accepts no other receipts from anybody except a holder of the cluster key, who could create them anyway. It checks the receipts before the change goes to the log, which takes about 2 µs for a small file. A copy that the master itself asked for, or that was found on a disk, is recorded with a receipt as well: another part may have that server's address. Receipts are valid for 7/8 of `delete_wait`. After that the copy may have been deleted, and the chunk is stored again. If a change is requested again because the first answer didn't arrive, it isn't refused for receipts that became too old meanwhile: it goes to the log without them, and gets the first answer if the change was made.

**Chunks are read by their hash.** That is 32 bytes which only the masters tell, to those who may see the file, so knowing a hash is the right to read its chunk. Chunk servers don't know buckets. This has consequences:

- Anyone who was once allowed to see a file can still read the chunks whose hashes they noted, as long as those chunks are stored and until their key is revoked.
- **Anyone who already has some content** (or can guess it, all of a chunk) **can find out whether it is stored**: the master says so to spare the upload. It doesn't say whose content it is. Preventing this would mean uploading everything again that another bucket has.
- Others can see how busy the cluster is, from the numbers of log entries, how full disks are, and how long answers take.

**Revoking** deletes the record. The active master refuses the key from then on, also on open connections and for a request that waits. Chunk servers say hello every 2 seconds with a checksum of the ids they know, and get the new list if theirs is different. They keep the list on disk, and continue with it when they can't reach a master. A chunk server that is shown a key it doesn't know asks a master immediately, so new keys work without delay.

**What a stolen key can do.**

- **A key for a mount** can do anything with the files in its buckets, and everything described above. It can also fill the disks, as anybody who stores chunks can, and ask for copies to be checked.
- **A key for a chunk server** can read any chunk whose hash it knows, which are those it has and is told to copy. It can say that it has lost copies, or where it is, and can pose as that server, but not as a master. A part that connects to a chunk server only checks that it is a chunk server, not which one. So on a network where the holder can take another server's address, they can stand in for that server too, but not give its receipts. The key can't list files or buckets.
- **A key for `admin`** can do everything, except read S3 secrets or make itself a master.
- **A key for `ui`** is as powerful as that, as it can create a token for control.

NFS clients aren't authenticated. NFS servers accept only listed addresses, loopback by default, and believe the uid a client gives.

### Another cluster key

The key can be changed while the cluster runs: [how](keys.md#another-cluster-key). A `cluster_key_file` may have two keys, the new one above the old one. A part that has both shows a certificate from the authority of each, both for the same public key and saying the same, and trusts either. So during the first round everybody can talk to everybody, whichever key they have.

**Parts with keys of their own** ask the active master every minute whether they know all current authorities, and within seconds when they are shown a certificate they don't know. If they don't know all of them, they get a certificate from each authority, for the same private key, and the list of authorities signed by all of them. A part accepts a list only if

- each authority in it signed it, for this very key, and
- the newest authority that the part knows is in it, and everything that comes after that one in the list was known before.

So an answer from before the change can't bring the old key back, and somebody who has only the old key can't add another one once a part knows the new key. The part writes its key file first, whole or not at all, and only then says that it has changed. The masters note in the log which key was the newest for the part.

**Data created with the key** changes over when all masters have the new key, which they tell each other. This applies to receipts of chunk servers (masters accept both kinds meanwhile), and to S3 secrets, which the active master encrypts again. Gossip changes over when all its members have the new key, and back if a member joins that doesn't have it. Copies of the metadata are created with the newest key, and can be read with either.

**When the old key is removed**, requests on open connections are refused too if the other side shows only the old key: each request is checked against what is trusted now, not what was trusted at the handshake. So a part that has accepted a new certificate opens new connections, and lets the earlier ones end once the requests on them are answered. `sennit key rotate --finish` refuses while a master, a part or a secret still depends on the old key.

**What changing the key doesn't undo:** while the old key is valid, its holder is as powerful as a master. They can create keys, read secrets, and mislead a part that hasn't heard of the new key yet. So the change shuts them out only from the moment it ends, and you must check for anything they did before.

### Connections, versions and alerts

**Connections are kept open.** Between two processes there is one connection for short requests and up to four for content, each carrying many requests at once, so no request waits for a new connection. A connection that wasn't used for 5 minutes is closed (`idle_time`), and one that gives no sign of life for 4 seconds while an answer is due is given up.

At most 1024 requests, with 256 MB in them, are worked on at the same time over one connection. The side that asks respects this limit and makes the rest wait on its own side, so the other side always continues reading: pings are answered and cancelled requests end, however busy the connection is. Requests that others may be waiting for have places of their own: the log, and a gateway's confirmation that it has forgotten something. A side that sends more than was agreed is cut off.

**A storage network** can be used by chunk servers and masters (`storage_listen`). Everybody is still known by the public address, which is the only one that is stored and that clients get. Masters ask each other for it every second. Chunk servers tell the active master theirs in each hello, and the answer has the storage addresses of all. A hello from before a chunk server was restarted can arrive late, after the network was down. The master ignores it while it hears from the newer run, as it could describe disks that have been replaced since. The requests of chunk servers and masters to each other then connect to the storage address instead of the public one. If that can't be reached within a second, they use the public address, and try the storage address every 5 seconds until it works again. So a machine that doesn't have its storage address yet when it starts, as can happen during a boot, doesn't wait: it looks for the address twice a second and listens there once it exists. Gossip stays on the public network, as machines that are only on that one can take part in it.

**Versions.** Each version works with the one before and the one after, by the second number. The version is in the certificate that each side shows (see above) and in gossip. Each side refuses a version that is further away and says which version it is. So machines are updated one after another. Masters are the delicate part, as all masters must get the same result from each entry in the log. So the state has a *level*, the version that all masters and chunk servers have reached. The active master raises the level once every one of them has reported it, and only from then on may it put entries in the log that the previous version doesn't know. A master that finds an entry it doesn't know stops, rather than continuing with a different state from the rest. `test/upgrade.sh` goes from one version to the next under load.

**Stopping the active master.** It hands over first. New requests wait at it, requests in progress finish, and its own work stops. Then it tells the next master who has which lease, what each watcher hasn't heard yet, who holds which folder, and which chunk servers are up. The next master needn't wait for leases to run out, as it knows them all, and what mounts have in memory stays valid. That is only right if nobody else was active in between. Another master would have begun its epoch with an entry in the log, so the next master compares: if its log, before its own first entry, doesn't end exactly where the previous master said, it forgets everything it was told and waits as after a failure. And a master that has handed over, or tried to, is never active in that epoch again.

**Alerts.** The active master checks its status every 10 seconds, notes what is wrong, and reports it by email or webhook once it has lasted. What was reported is in a small list that the active master gives the other masters after each change and every minute. Each keeps it in its data folder, and a master that becomes active uses the newest list that any of them has. The list isn't in the log, as a master of an older version would refuse a command it doesn't know, and then no longer have the same state as the others. The price is that a message can be sent twice. Metrics show what that same check saw, so a scrape asks nothing of a master. [Monitoring](monitoring.md) has the rest.

**The web UI's graphs** come from counters: chunk servers count what clients read and write and what they fetch from each other, and tell the active master along with the rest of their state. The UI asks for the status every 5 seconds and keeps the figures itself, in memory: an hour of them, and a day by the minute. So the graphs continue when another master takes over, and start from empty when that UI is restarted. Each UI has its own figures.

## Would CRDTs do for the file metadata?

A CRDT is data that several machines change without asking each other, and that always merges to the same result.

**For uid, gid, mode and S3 metadata: mostly yes.** Keep each with its own timestamp, let the newest win, and a `chmod` on one master and a `chown` on another both survive, with no leader to wait for. That is a real gain, with limits: of two simultaneous `chmod`s one is dropped silently, "newest" is only as good as the clocks, and `chown` clearing the setuid bit ties two attributes together. Size and mtime don't stand alone either, as they follow from the content.

**For the rest, merging gives *an* answer but not the *right* one:**

| Needed | What goes wrong when both sides of a split accept it and merge later |
| --- | --- |
| Create only if absent (`O_EXCL`, `If-None-Match`) | Both clients are told they created it. Lock files and `git` depend on only one being told so |
| Write only if unchanged (`If-Match`) | Both succeed, and one client's write is discarded after the client was told it succeeded |
| Unique names in a folder | Two different files with one name. One must be renamed or hidden |
| Moving folders | `a` into `b` here and `b` into `a` there create a loop. Known CRDTs for this undo one of the moves, after it was acknowledged |
| Deleting unused chunks | "Nothing uses it" is never certain while an unseen master may have just used it. So never delete, or wait for every master, including the dead one |
| Quotas and enough copies | Each side stays within the limit and the total doesn't |

**And merging doesn't protect an acknowledged write.** If one master accepts it and is lost before passing it on, there is nothing to merge. Avoiding that needs a majority to have the write before the answer, and once each write waits for a majority, the CRDT's gain, writing without the others, is gone. What remains is its cost: keeping markers for deleted things until everyone has seen them.

CRDTs would be worth it if each half of a split had to keep accepting writes, such as between two sites. That isn't wanted here: SennitFS is for one LAN, and stopping is better than losing data.

**So file metadata is in the log, all of it.** Splitting it, with uid and mode as CRDTs and the rest in the log, would add a second set of rules for no gain. Merging data is still used where it fits: gossip's membership, which only says who is around.

## Writing to disk

Writes and flushes should be few, as consumer SSDs are slow at flushing (fsync) and wear out, **and no files may be lost**. So what protects a write is that it is on several machines, and disks are told to store it in the background:

`flush_every`, for `[master]` and `[chunks]` each, is **"1s"** by default. Everything written in that time is flushed together. `"0s"` flushes before each answer.

| | "1s" (default) | "0s" |
| --- | --- | --- |
| A process is killed or crashes, anywhere | Nothing lost | Nothing lost |
| **One machine** loses power, crashes or is destroyed | **Nothing lost** | Nothing lost |
| One disk is lost | Nothing lost | Nothing lost |
| **Most or all machines lose power at the same moment** | **Up to about the last second of changes can be gone.** A database written in that second may be damaged, and a file created or replaced in it unreadable. Files that weren't changed are untouched | Nothing lost, if the disks are honest about flushing |
| All masters are permanently lost | Everything done since the last `sennit master backup`, or everything if there is no backup | The same |
| As many machines as there are copies are permanently lost at once. For data that was just written: as many as there are write copies | Chunks that were only on those machines | The same |

What is saved first doesn't matter for the last second: after such a power cut the masters go back to the newest log any of them has. Chunks that this log refers to and that didn't reach a disk are found by the check after every start, and reported. The log, the chunks and the journals each go back to when they were last flushed, which isn't the same moment. So the result may be a state that the file never had, which a database doesn't expect.

**A disk that hangs** is worse than one that fails, as nothing reports it. After 10 seconds without an answer, a master with such a disk gives up being active, and a chunk server reports the disk as failed and accepts nothing more on it. Until then writes wait. When the disk answers again, it is used again. Anything a master was writing at the time doesn't count, and the next entry overwrites it.

**A UPS that shuts the machines down closes this gap**, as a proper stop flushes everything. The other way is `"0s"`. What that costs is in [benchmarks.md](benchmarks.md).

Whether a disk honours a flush can't be checked. The consumer SSDs that SennitFS is designed for have no power-loss protection.

## Pebble and packs, and not Badger

The choice was between Badger and files, and the criteria were speed, simplicity, scaling to 100 million files and easy recovery. Both Badger and plain files were measured. They wrote about 35 bytes for each byte of a small file with flushing on, with one or two flushes for each file. So:

- **Chunks are in packs**, which write 1.0 to 1.2 bytes for each byte.
- **Metadata is in Pebble**, the storage engine of CockroachDB: changes collect in memory and are written in batches. Keeping all metadata in memory with snapshots was considered, but 100 million files would take tens of gigabytes on each master, and a snapshot would write all of it each time. Pebble writes only what changed.
- **The log is SennitFS's own**, in files that are only added to. The state on disk can be behind the log: after a crash the log is applied again.

## Not included

- S3 ACLs, and policies beyond [what is written](policies.md).
- NFS with Kerberos. The server believes what a client says about who its users are.
- Reclaiming NFS locks after a server restarts. The locks are lost, and the client is told.
- Extended attributes and POSIX ACLs. Zones: SennitFS is for one LAN.
- The `knot` plugin.
