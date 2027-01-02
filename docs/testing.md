# Testing

Unless stated otherwise, all tests ran on one Mac (18 cores) in December 2026, with Linux in containers (OrbStack). Tests on real servers are marked as such. **Not tested: a real power cut, days of use, terabytes, or more than 10 million files.**

Commit `9bd83f3` was tested separately on three servers: the active master was cut off 24 times (91,954 files) and killed 4 times (18,957 files), and no file was lost. With `3743ff0` the active master was killed 12 times while a mount was writing: the longest wait was 4.6 s, and none of 50,439 files was lost or wrong. With `9f7d2d1` the real project was copied four times, about 650,000 files. All contents were right, but one folder had the wrong time.

## Found on the servers

**A folder with the wrong time**, in one of four copies of the real project with `9f7d2d1`. rsync finished without an error and all contents were right, but the folder had the time at which it was copied instead of its original time.

A mount that creates files in its own memory also remembers when each folder last changed, because the masters don't know yet. When the mount remembered this for more than 10,000 folders, it dropped all of these notes, including those for folders whose files weren't saved yet. For a moment, such a folder seemed to have its old time. rsync checks the time at the end and sets it only if it is wrong, so it left the folder alone. Then the files were saved, and the folder got the time of that save. Now the mount keeps each note until the files are saved.

- The fault was reproduced in a container with 0.2 ms added to each packet, by copying 9,000 to 12,000 small folders. Two copies without the notes had 580 and 105 wrong folders. Three copies that dropped all notes above 20 folders had 16, 0 and 13. Four copies with the fix had none.
- With the original limit of 10,000, no folder was wrong in 4 copies of 9,000 folders and 3 copies of 24,000 folders without the delay. So this is **very likely, but not proven, what happened on the servers**.
- With the fix, six copies on the servers had no wrong folder. If the fault really did affect one copy in four before, six good copies would still happen by luck in 18 of 100 cases.
- `TestHoldFolderTimeManyFolders` fails without the fix. The fault is older than `9f7d2d1`, so copies made with earlier commits can have it too. Running `rsync -a` again corrects the times.

**A folder's time that moved after it was shown**, fixed in 0.12. It is a smaller version of the same problem. The mount showed the time at which it had created the last file in a folder, but the masters set their own time when that was saved, usually about 11 ms later. If a second ended in between, rsync found the right time and left it, and then it changed.

- Copies were timed so that a second ended just then. With 0.11.1, 13 of 25 had folders with another time, and with 0.12 none of 50. On an ordinary disk there were none either.
- `TestHoldFolderTimeStays` checks it for files and folders that are created, replaced and removed, also with clocks that differ by a minute. `TestHoldFolderTimeGoesOn` checks that each change gives a later time, also when the changes are saved in the opposite order or a clock is set back.

## Failures on real servers

These tests ran on 1 January 2027, with 0.8.1 and the code that became 0.8.2. There were three small servers with consumer SSDs and 2.5 Gbit/s between them, each running a master and a chunk server, and a fourth machine with a mount. Eight programs worked on the mount all the time: they created files with `fsync`, replaced files by renaming, wrote 4 KB in place, used SQLite with both kinds of journal, wrote files without ever syncing them, and deleted files. Everything that was confirmed to the programs was recorded, and compared through a fresh mount afterwards.

The disks were image files under device-mapper. This way a disk can be made to fail, to hang, or to stop accepting any data at a given moment, as in a power cut. **That is close to a real power cut, but not the same:** it doesn't cover what an SSD does with its own cache.

| What was done, under load | Compared | Missing or wrong | Longest wait |
| --- | --- | --- | --- |
| The active server killed, 3 times | 25,041 | 0 | 4.0 s |
| Power cut to one server, 3 times | 27,963 | 0 | 3.8 s |
| **Power cut to all three at the same moment**, `flush_every = "0s"`, 6 times | 3,262 to 5,754 each | 0 of what was synced | |
| The same with the default, `"1s"`, 7 times | 7,500 to 12,000 each | **294 to 877: the last 0.6 to 1 s** | |
| One server and both its disks lost, and replaced by an empty server | 48,755 | 0 | 3.7 s |
| A chunk disk, then the active master's disk, hang for 40 s or more (0.8.1) | 14,769 | 0 | 40.9 s for the first, 82 s for the second |
| The same with 0.8.2, 40 s each | 46,522 | 0 | 11.3 s |
| A chunk disk, then the active master's disk, die and are replaced (0.8.1) | 159,895 | 0 | 2.2 s |
| The same with 0.8.2 | 65,134 | 0 | 2.3 s |
| The cluster key changed, twice | 58,679 | 0 | 0.5 s |
| All three masters lose their data, and the cluster is started again from a backup of the metadata. 1.3 million files. Only what was confirmed before the backup is compared (0.8.1) | 16,181 | **2,747** | |
| The same with 0.8.2 | 15,358 | 0 | |
| Upgrade from 0.8.1 to 0.8.2, one server after another | 40,304 | 0 | 0.2 s |

While some disks were dead, the others filled up, because they were small, and programs were told that there was no space left. In the second of these runs, a database could not be opened in place after that, as SQLite has to write in order to open it. A copy of the database was intact and had all 57,439 rows.

**What the default can cost when all servers lose power at once.** In 2 of the 5 cuts that were compared fully, an SQLite database that was being written was damaged. In 2 of the 7 cuts, files created or replaced in the last second couldn't be read. Files that weren't being changed were fine. [What to do about that](production.md#when-the-power-goes-everywhere).

**What was found and fixed in 0.8.2:**

- A disk that hung, instead of failing, stopped all writes for as long as it hung, and no other master took over.
- With a dead disk under the metadata, Pebble retried a thousand times a second and logged each attempt. Stopping the server took 90 s, until systemd killed it.
- Reading a file whose content has no copy left waited forever. It now returns an error.
- **`sennit master backup` left out changes that were only in [journals](journals.md):** the last synced changes to databases and other files that are changed in small steps. After a rescue, such a database could be damaged. `test/rescue.sh` now writes to a database during the backup, and fails with 0.8.1.

## The failure test

`test/fault/run.sh`. Each run is a cluster of real processes in one container, each process with its own network address. While 12 clients write all the time, one process after another is killed, paused, cut off (in both directions, or only in one), or brought back with old or no data.

**What is checked:** every acknowledged write is recorded, and its content is compared later through another client, both during the run and for all writes again at the end. Clients also race to create the same name, and only one may win. At the end all masters must have the same state. With chunk servers, each chunk in use must be stored exactly twice, with nothing left over.

| On the current code | |
| --- | --- |
| Runs with 60 s of faults | 24, all passed. 4 had 5 masters, and 4 tested metadata alone |
| **Acknowledged writes lost or wrong** | **0 of 1,030,739** |
| Reads checked by content during the runs | 1,323,361 |
| Races for one name, each won by exactly one client | 138,429 |
| Times the active master was cut off | 27, or 39 including the times when something else failed too |
| Longest time without writes after that | usually 4 to 5 s, once 11 s |

Faults: the active master and other masters killed, paused, cut off in one or both directions, brought back with old data (7) or none (7); all masters killed at once (5); chunk servers killed, paused, cut off, brought back with old data (4) or none (8); a disk lost (8); chunks damaged on the disk (1); all chunk servers killed (1).

Since 0.9.0, masters wait for no client. 8 more runs with that version all passed, with 0 of 332,232 acknowledged writes lost. Before that, there were 80 runs after changes to the mount, for `sennit clone` and for write copies: all passed, with 0 of 3,637,172 acknowledged writes lost.

**With 3 copies, of which a write waits for 2**, there were 16 runs with the same faults: all passed, 0 of 783,491 acknowledged writes were lost, and at the end each chunk was stored exactly 3 times. The command is `test/fault/run.sh 8 4 -chunks 4 -copies 3 -write-copies 2`. Other tests cover this area too:

- `test/copies.sh` also writes with one of three chunk servers down, kills the active master while copies are still missing, and measures how much the writer's machine sends.
- `test/network.sh` has three machines on a public and a storage network, and a fourth, like a laptop, with its own NFS server and only the public network. For 100 MB written there with 3 copies, 101 MB arrived over the public network and 202 MB over the storage network. Nothing of the laptop was seen on the storage network, and no chunks and nothing of the masters' log between the servers on the public one. When the storage network failed, the longest a synced write waited was 6 s in one run and 9 s in another. After that, all 302 MB arrived over the public network. When a lost disk was repaired, 303 MB went over the storage network, and less than 1 MB over the public one. A chunk server with its own key and the masters' storage addresses never talked to them over the public network. The test starts with everything on the storage network and moves the running cluster as described in [Configuration](configuration.md#a-separate-storage-network). A machine that starts before it has its storage address works over the public network, and uses the storage network once the address is there.
- `TestCopyStaysApart` changes a clone, and then its source, in nine ways and clears away unused data. The other one stayed unchanged each time.
- In `test/locks.sh`, four programs on two mounts add to one number under a lock, about 30,000 times in all. No addition was lost with `flock` or `fcntl`, nor when the active master was killed meanwhile. The longest wait was 3 s, and 6 s with the failover. A lock held by a mount that was killed became free after 61 s.
- `TestWriteCopies` covers the rules for write copies. Six of these rules were broken one at a time, and the test noticed each.

**Before the storage was changed** from Badger to packs, Pebble and SennitFS's own log, 75 other runs had 1,059,985 acknowledged writes and lost none. One of them failed because a scan reported chunks as missing that had just been written. The scan was fixed, not the test.

### What it doesn't cover

- Two failures at once, other than "all killed" and "active cut off while another is paused".
- Clocks that are wrong.
- Real power loss. When a process is killed, the operating system still has what the process wrote. **With a power loss it doesn't, and that was only simulated**, in the tests of the log and of the chunk store. The chunk store tests cut a pack at the point where it was last flushed, with the index written out.

## The log in simulation

`go test ./internal/mlog`. The masters' log runs on virtual time, with a network that loses, delays and repeats messages, and disks that go back to an earlier state. Masters are told to take over at random, several at once, so the advice on who should lead is as bad as it can be.

- **Power cuts:** a master can lose the last part of what it wrote, either one master alone or all at once. An acknowledged write must survive any power cut of one machine. After a power cut of all machines, the masters must agree again, and only data that was on no disk may be lost.
- **Masters are added, removed, moved to other addresses and rescued** during the runs. In each set of masters that counts, no more masters lose their data at once than are allowed to.
- 4,000 runs on the current code: 2.3 million changes acknowledged, 10,700 masters added and 7,600 removed, 56,000 takeovers, 26,000 disks lost, 13,500 power cuts of one machine and 2,000 of all. Nothing was lost that shouldn't be, and each cluster was still working at the end.
- **What longer runs found:** about 1 in 4,000 runs stopped making progress for no good reason, and none lost anything. Each cause now has a test and is described in `docs/design.md`:
  - A change of masters was reported as done when only one master knew about it.
  - A master that had recovered was taken for one with old data again.
  - A master came back with its list in another order.
  - A master was offered a second number after a power cut everywhere.
  - A master that was added while the active master died never asked to join.
- **Longer runs with new seeds found four more**, and each has had a test since:
  - A set of masters that had been given up still counted.
  - A master that was being removed got another number too early.
  - A master believed it was new because of a message from before its disk was replaced by an old copy. Acknowledged changes were lost, once in about 32,000 runs.
  - A master that had copied something from a later epoch still listened to the previous active master.
- After those fixes, one of 45,000 runs stopped making progress because more masters had forgotten their data than are allowed to (see `docs/design.md`). The simulation now allows for this. The next 45,000 runs, with other seeds, all passed; 3,000 of them had the race detector on.
- **Messages are no longer delivered after a power cut everywhere.** In one of 10,000 runs the simulation delivered such a message, seconds later and to a process that had started since. It brought back changes that had been lost in the power cut, on one master alone, which then stopped. This can't happen with a real message: its connection was to the previous process, and everything that could have held the message was without power. Messages that arrive late, or twice, after any other event are still part of the simulation.
- `test/mutate-mlog.sh` breaks 40 rules one at a time, and a test notices each.
- **Work done ahead, and records kept in memory:** `TestWorkAhead` compares a state that works ahead with one that does not, including when other entries arrive in the end. In all tests, each record found in memory is compared with the database. `test/mutate-ahead.sh` breaks 8 rules one at a time, and a test notices each.

## Adding and removing masters

- **`test/masters.sh`** passed, with real processes in a container. Files were written the whole time, and each was checked afterwards. One process with data grows to three masters and three chunk servers, the number of copies is raised, the first machine is destroyed and replaced, and the cluster shrinks to one master again. None of 1,951 files was missing or wrong, and the longest wait was 2.2 s.
- **Data created by 0.1.0** was opened with the same masters, and one master was added and one removed. The code for that was removed once the servers ran 0.2.0.
- **Not tested:** five masters with real processes, adding and removing masters on real networks, and two changes of address at once.

## All masters lost

- **`test/rescue.sh`** passed. It uses a real cluster of three masters and four chunk servers through a mount and S3. A copy of the metadata is created, more files are written, changed and deleted, the data of all masters is deleted, and the cluster is started again from a copy on the chunk servers. All 4,125 files and links were as they had been at the time of the copy: content, owner, mode and time. So were buckets, S3 users and S3 metadata. The cluster accepted writes 3 s after the masters started. A chunk server that had been away joined with nothing damaged, and an old master's disk was refused.
- **`TestRescue`, `TestRescueDamaged`**: chunk servers keep running during the rescue, content that was deleted after the copy is noticed and named, chunks from after the copy are kept, and two old masters, a majority, stop. One in eight runs of the log's simulation is a rescued cluster.
- `test/mutate-rescue.sh` breaks 14 rules one at a time, and a test notices each.
- **`test/promote.sh`** passed on 2 January 2027: the active one of two masters is killed while a program on a mount writes synced files and another a database, and the other master is promoted. All of about 9,700 files and 18,900 rows that were synced are there, both programs continue on the same mount, and the killed master is refused when it comes back. `TestPromote` and `TestPromoteUntold` check the same with the last change acknowledged just before. They fail if the end of the log is left out: the last file is missing then.
- **Found by the container test and not by the first unit test:** no master became active after a rescue, as gossip elects nobody until a majority is ready. Since then a rescued cluster starts with one master.
- **One million small files** in a container with 4 cores for everything: a copy of the metadata is 126 MiB and takes 1.3 to 1.8 s. With one copy after another and no pause between them, files were still created at 3,800 to 5,700 a second, against 4,900 to 6,200 without copies; the machine was busy with other tests too. In one round of five it was only 2,000 a second. For this reason a daily copy is not slowed down on purpose. A rescue took 2.2 s, and a master was active 4 s after the masters were started.

Not tested: copies between versions of SennitFS, machines that are really separate, more than 2.1 million files, and old masters that start while the new ones can't be reached, which is a known gap.

## Full disks

**`test/full.sh`** passed. It uses a real cluster in a container, where each chunk server and each master has a small ext4 filesystem of its own. These were filled through a mount, with synced writes, over S3 and by other files. Acknowledged data was compared by checksum each time, and nothing was missing or wrong.

| Tested | Before | Now |
| --- | --- | --- |
| All chunk disks full | Writes and even listing the folder hung forever | "No space left" immediately, S3 answers 507. Reading, deleting and creating folders work |
| Files deleted after that | Not reached, as listing them hung | Writing works again without a restart |
| A disk filled to the last byte by something else | Two of three chunk servers crashed and didn't start | They run, start, and continue once there is space |
| A small disk beside large ones, draining and repair without enough space | Writes hung when the large disks were nearly full, 2 of 78 files couldn't be read in time, and `status` didn't say why draining had stopped | The cluster is full only when the large disks are. `status` says what is waiting, and it continues automatically |
| Disks of the masters full: one, two, all three | With one full, another master took over. With two or three, writes hung, reading failed, and the cluster didn't recover automatically | Writes fail immediately, reading keeps working, and writing works again once there is space |
| Chunk server and active master killed while full | Not reached with full chunk disks | Both start, and nothing is missing |
| SQLite, with and without WAL | Both hung, and so did listing the folder | "Database or disk is full". It continues once there is space, intact and with every row |
| A mount's disk cache full | Worked | Works |

Since 0.6.0, journals leave the same free space on a disk as chunks do. Before, only chunks did, and many journals could fill a disk to its last byte. `TestJournalsLeaveRoom` and `TestJournalWithoutRoom` cover this.

The script sets the waits before deleting to 8 s, and writing worked again 26 to 29 s after files were deleted. With the default times (`PARTS=times test/full.sh`) it took 21 minutes after a file of 300 MB was emptied, and 81 minutes after files were deleted.

- **Found by SQLite only:** an unlock that failed for lack of space locked the database permanently. Also, refusing data that the kernel saves from mapped memory made the database look damaged, though it wasn't.
- **The simulation of the masters' log** fills disks at random moments in half of its runs: 6,000 passed.
- **Not tested:** disks of a realistic size that have been in use for a long time, other filesystems than ext4, MariaDB on a full cluster, and running out of inodes.

## The mount

- **Files created in a mount's own memory:** `go test ./internal/clienttest` runs a client that does this in a test cluster, against other clients that ask for the files at any moment, with answers lost and masters changing. `test/mutate-holds.sh` breaks thirty-four of these rules one at a time, and a test notices each.
- **Locks that a mount keeps** are tested in the same test cluster: clients are cut off, sessions end, answers are lost and masters change, while several programs compete for one lock and several clients write in one piece of a file. `test/mutate-sync.sh` breaks 14 rules one at a time, and a test notices each.
- **`test/locks.sh` found a fault that no test in memory could:** a lock moved to the other mount right after a write, and the program there then read an empty file. The kernel had been told twice that the file had changed, the second time while it was waiting for the new size, and so it kept the old size. 9 of 44 runs failed, and none of 240 since the fix.
- **What is dropped from memory and when**: `go test ./internal/client`. It also compares the memory that SennitFS counts with what Go really uses, which is 1.1 to 1.2 times as much.
- **`test/mount.sh`** passed, with real processes. A mount killed with `kill -9` while creating files lost only files closed in the last 10 to 11 ms (29 of 8,220, 46 of 18,501 and 34 of 18,585), and none that was synced. With `--sync` it lost none. A mount that was stopped while in use, or unmounted immediately, lost none either. When the active master was frozen while two mounts wrote 33,531 and 35,876 files, there was no error, no file was lost, and the longest wait was 4.4 s.
- **`test/promises.sh`: what a program was told is safe is still there after its mount was killed.** A program asks for safety in 23 ways at once: with `fsync` of files and of folders, `O_SYNC` and `msync`, combined with appending, shortening, replacing, removing, renaming, moving, linking, changing modes and times, and SQLite with four kinds of journal. Each mount is killed right after one of these was confirmed as safe. In one round a chunk server is killed as well, and in another the active master. Another mount then checks the result. The test fails with the version before the fix for SQLite's journal in 0.9.0: a file that had been removed was back.
- **`test/promises.sh` found two faults in 0.9.0 before it was released.**
  - Files that nobody synced could wait for a long time when a program created them faster than the cluster stored them. With an artificially slow cluster, 18,898 of 20,422 files were lost with the mount, closed up to 7 s before. Now creating more files waits as soon as a closed one has waited for 0.1 s, and the same test lost none of 3,896. This was also tested on three real servers, in two runs and once with the active master killed as well: all 36,770 steps that were confirmed as safe were there. Of 19,828 files that nobody synced, 24 were lost, closed in the last 0.01 s.
  - A mount that was killed while a file was written through a memory mapping could leave programs hanging, and a new mount as well. The new mount now gives up after 10 s and says what to do.
- **Killed while it replaced 400 files** again and again, with `kill -9`: each file was there afterwards, either old or new, and complete. This is part of `test/mount.sh`.
- **Killing the active master while a mount saves** made a save wait 30 s on real servers, with nothing lost. This was reproduced here in 4 of 4 containers. After the fix, in 12 kills in 6 containers, the longest wait was 3.2 to 4.3 s, and there is a test that fails without the fix.
- **`test/tree.sh`** compared copies of up to 400,000 files with the originals. This found one real fault, since fixed: files slightly larger than 32 MiB lost the time that rsync had set.

## Rebalancing storage

- **`go test ./internal/master`** tests the planner on 1,500 random layouts of machines, servers and disks of unequal size. Each move left the copies on different machines, made the disks more even and overfilled none. Moving came to an end, little more was moved than the amount above the average, and with single copies every layout came out even. The other layouts that stay uneven are those where the machines don't allow more. The master's part is tested against simulated chunk servers that only remember which copies they have. These tests cover a new copy that can't be read, remaining copies that can't be read, a master that fails between the two log entries, a target that fails, a server that restarts, rebalancing switched off, and draining a disk.
- **Each safety rule was left out once** and a test failed each time: reading the new copy back, reading the remaining copies, flushing before the old copy is deleted, one copy per machine, counting copies that are condemned (marked for deletion) and copies that have arrived, waiting for a restarting server, not filling a drained disk, keeping a drain when a server reconnects, leaving a failed target alone, the off switch, and never moving data so that two disks only swap places.
- **`test/balance.sh`** passed: a real cluster in a container with disks of 1 and 2 GB, with files written and read the whole time. A server was added while the active master was killed, a disk was added while its server was killed, a limit was reduced, a rebalance was requested by hand, and a disk was drained while the master was killed, and then removed from the cluster. No write or read failed, all content was right when read again, and no chunk was left with too few or too many copies.

- **After a restart of a chunk server** (`-run AfterRestart`): chunks that it lost are copied again, and if it lost nothing, nothing is copied.
- **With a million condemned copies**, a new plan took 260 ms on a laptop and 2.4 s on a small server, every 5 seconds. Now a running total of the condemned copies on each disk is kept, and a plan takes 0.02 ms on the laptop (lower is better; `-bench PlanCondemned`). `go test ./internal/meta -run Leaving`, and the check at the end of many tests, compare this total with the actual sum.

Not tested: large clusters, how long a scan of 100 million chunks takes, and disks that really differ in size, without a limit set.

## Keys

- **`go test ./internal/meta ./internal/wire ./internal/app`**: every path, command and query must have an entry that says who may use it, or the test fails. A key that may write to one bucket and read another is tried against everything that names a file, folder, upload or bucket, in its own buckets and in another's. The tests also cover what the key is told about changes, receipts that are made up or altered, and another key's sessions, watchers and file numbers. They cover certificates that are from another cluster, self-signed, or changed to another role or public key, and check that a peer with another version is refused for that reason first.
- **`go test ./internal/master -run TestKeys`**: 3 masters and 2 chunk servers over TLS, each with its own key. It repeats the checks above with requests made by hand, and adds made-up receipts for content that another bucket shares, a master that stops, a revoked key, and a chunk server that is restarted without a master.
- **`test/keys.sh`**: a whole cluster of processes in a container, with real mounts and S3 servers. See the top of the file.
- **The failure test** runs with separate keys for the chunk servers and one key for the clients that is limited to their bucket (`-keys=false` uses the cluster key everywhere).

- **Users and tokens**: `go test ./internal/master -run TestToken` checks over TLS what a token can do while the user's rights change. `go test ./internal/ui` checks that a user with read-only access is refused every request that changes something, and what a change does to users who are signed in. `test/keys.sh` tests this with a real mount, an NFS server and a web UI.

- **Receipts:** `go test ./internal/meta -run Receipts` makes sure that each request that can contain receipts is checked, with a limited and an unlimited key. `go test ./internal/master -run Receipts` checks that copies ordered by repair aren't recorded without a chunk server's own receipt.

- **Changing the cluster key:**
  - `go test ./internal/wire -run "Change|Take"` checks who can reach whom at each step, and that the old key opens nothing at the end, not even on connections that are already open. It also checks that a component that is never idle moves to new connections, and that a component accepts no list of authorities that is old, forged or combined from two lists.
  - `go test ./internal/master -run ChangeClusterKey` goes through the whole change with 3 masters, 2 chunk servers and S3 secrets while files are written.
  - **`test/rotate.sh`** does the change as an operator would, in a container: the key file is copied from machine to machine and each machine is restarted twice. It includes a mount that writes all the time and can't save its key, a key that was away, and gossip switching to the new key. 6,700 files were written meanwhile, all were right afterwards, and the longest wait of a write was 0.06 s.

**Until 0.7 seven checks in `test/keys.sh` tested nothing**: they expected a command to fail, and it failed because the script called it incorrectly. When called correctly, all seven are refused as they should be. (One check had to be rewritten: it first deleted the files of a bucket, which that user is allowed to do.)

Not tested: many keys (each chunk server gets the list of all ids whenever one changes), and moving a real cluster away from the cluster key.

## sennit clone

- **`go test ./internal/tree`** runs against a cluster in memory. Random folders are copied over others with and without `--delete` and excludes, while one in four requests or answers is lost. A copy is stopped again and again and continues each time. In another test, other clients change and delete files in the source during the copy, and each copied file was one complete version. No content was read or stored for a copy in the same bucket.
- **Cloning a folder as a whole**: `TestWholeRandom` clones folders, and clones clones that are not filled yet, while two clients create, write, move, link and remove things in all of them. Requests and answers are lost in half of the 24 runs, and everything is compared with a simple model. `test/mutate-clone.sh` breaks the rules one at a time, 12 in all, and each was noticed. The failure test also clones its folders and continues writing in the source or the clone: 3 runs with 900 clones passed, with nothing lost or mixed up. `test/whole.sh` measures how long a clone takes.
- **What a user may do**: the rules are tested in `go test ./internal/tree`, and with a real mount in `test/clone.sh`: root, ordinary users, a group, sticky and setgid folders, root without capabilities, a user namespace, folders that are mounted read-only or separately, and requests made by hand that bypass the command. This found that an answer could contain parts of another user's answer, that an owner set just before didn't count, and that several clones at once ended each other. All three were fixed before the command was used anywhere. A separate review of the code then found nine more faults, such as getting at folders hidden from a container and holding a copy up until permissions had changed. Those were fixed too, and so was a way around the first of these fixes, using `chroot`. The main ones have tests: `TestChangedMeanwhile`, `TestMountsIn` and parts of `test/clone.sh`.
- **Excludes** were compared with rsync 3 itself. The last long run, 3,370 random patterns, had no difference. It left out `**/***` and patterns with `\/`, which do differ. rsync treats `é` as two characters, and `sennit clone` as one.
- **`test/mount.sh`** copies files that were just created through a mount, and compares the result with a copy by rsync and through a second mount. Eight copies made while the active master was frozen and another took over were all right.

## The disk

**Small changes in large chunks (layers).** `TestLayers*` and `TestFold*` cover 1,500 steps of small and large writes, cuts and reads by two clients, compared with a model. They also cover six clients writing one chunk at once with lost answers, folding layers while others write, and folds that arrive late. Nine faults were added on purpose, and the tests noticed all of them. `test/fault/run.sh` also writes many small changes, with 128 KiB chunks: 3 runs passed. `test/db.sh` kills MariaDB and SQLite while they write.

**Compressed chunks** go through the same chunk store tests as other chunks: random work compared with a model, power cuts, killed processes and damage. Half of what `test/fault/run.sh` writes is compressible. A folder with 110,937 files came back unchanged.

**A cluster from the version before version numbers** was started again with 0.1.0: its data was read, compared and changed. The old and the new version refused each other, and the old one refused the new one's disks.

**A mount could not be ended, not even by SIGKILL,** if no master was active when it started: it waited in the kernel for its own answer. This is fixed, and was tested with no master and with one of three.

The race detector found one fault in the chunk store that could have stopped a chunk server during compaction. It is fixed.

## Test suites

`test/posix.sh` runs pjdfstest (8,798 checks) on a mount, and fsx with mmap on for a minute. `test/nfs-suites.sh 3` or `4` runs the Connectathon tests (cthon04: basic, general and special, and lock for 4) and pjdfstest through Linux's client. For 4 it also runs pynfs's NFSv4.0 server tests (601 of its 689: those it calls `all`). Everything runs on a whole cluster in a container, from pinned commits built into an image (`test/suites/Dockerfile`), and takes 2 to 3 minutes for each script. Both scripts accept a pattern to run only some tests, such as `test/posix.sh link`.

Tests that are expected to fail are listed in `test/suites/`, one per line with the reason. A script fails if any other test fails, if a listed test passes, if a listed test didn't run, or if a suite ran fewer tests than it says it has. A test that is skipped because a test it needs failed counts as failed. The same pjdfstest passes all 8,798 checks on tmpfs (`SUITES_ON=tmpfs test/posix.sh`), so the failures on SennitFS aren't caused by the environment.

On 30 December 2026, before hard links and special files were supported, the lists held only what SennitFS can't have. fsx passed. These failed: 3,671 pjdfstest checks on the mount, 3,680 on NFSv3 and 3,684 on NFSv4.0, nearly all because special files and hard links were missing; 3 of the Connectathon tests, all because of `link`; and 430 of the pynfs tests, most of them because `OPEN` with a share reservation is refused.

With hard links, special files and the fixes since then:

| | Passed | Listed as expected to fail |
| --- | --- | --- |
| pjdfstest on the mount | 8,794 of 8,798 | 4: a folder's link count is 1, as in btrfs |
| pjdfstest on NFSv3 | 8,792 | those 4, 1 for an open file that the client renames instead of removing it, and 1 for a time that doesn't fit in 32 bits |
| pjdfstest on NFSv4.0 | 8,793 | those 4, and the open file |
| Connectathon tests, NFSv3 and v4.0 | all 30 and 32 | |
| pynfs | 409 of 601 | 181 for share reservations, 8 for Kerberos, 2 for ACLs, 1 open fault |
| those 181 with `pynfs-nodeny` | 148 | 9 that test a share reservation, 3 for behaviour that a server may choose or that is on purpose, and 21 open faults |

`pynfs-nodeny` is a copy of pynfs with one line changed, so that it sends no share denies. Without this change most of pynfs stops at its first `OPEN`. The lists call known, unfixed faults **open faults**. Most of them are that SennitFS accepts an old state number or a wrong sequence number, which the clients of Linux and macOS only send after a broken connection. One can be noticed in use: the locks of an NFSv4 client that died are freed after 270 seconds, and not after 90 when another client wants them.

**What the suites found:**

- Over NFSv4.0, a file's owner who had removed their own write permission could still empty the file with `O_TRUNC`, because the server didn't check what the file had been opened for.
- Requests in several fragments were refused. No kernel's client sends these.
- Closing a file left its locks in place.

All three have tests in `internal/nfs` or go-nfs.

**`chmod/00.t` failed occasionally on the mount up to version 0.12** (checks 88 and 92). A new file or folder showed the mount's time as its change time (ctime), and got the master's time when it was saved, about 11 ms later. The test noticed this when a second ended in between. In `test/ctime.py`, which compares the times exactly, 1,271 of 1,280 files and folders had a time that moved. Now none has, as the masters use [the time that was shown](design.md#keeping-metadata-in-memory).

## Versions, locks, lifecycle rules, tags and policies

These tests ran on one Mac, with the cluster in memory unless stated otherwise.

- **A random model** (`TestVersionsModel` and others in `internal/meta`): puts, deletes, uploads, tags, locks, snapshots, clones, renames, writes as a mount makes them, passing days and lifecycle rules are compared with a simple model in Go. After each step, the S3 listing, the view of a mount, the sizes, and how often each chunk is used must all match.
- **Three real masters** (`TestLifecycle` in `internal/master`): rules are carried out while the active master is stopped, while a clone is being filled, while a mount holds the folder, and after a rescue.
- **Over HTTP with AWS's signature** (`internal/s3`): every operation, what is refused, versions read while they are replaced, requests repeated after a lost answer, and policies with users, with admins, and without a key. rclone's versions, `backend versioning` and `cleanup-hidden` are tested as well.
- **Fuzzing**, a minute each: the XML of all settings (1.45 million inputs), policies (9.8 million), and patterns with `*` and `?` compared with Go's regular expressions. Nothing was found.
- **Not tested:** Terraform, years that really pass, and a bucket with millions of old versions. The test with real failures (`test/fault/run.sh`) has not been run since these features were built.

## S3 and NFS

- **`test/nfs.sh`**, NFSv3 and v4.0, passed. It uses a whole cluster, with both NFS servers mounted by Linux: files written over one protocol are read over the other, uid, gid and mode are kept, files are renamed, and a few bytes inside a file are changed. Then programs write through both servers while the active master is paused for 15 s and a chunk server for 10 s. No write failed, and all of them were right when read through the other server and over S3.
- **`govulncheck`** on 28 December 2026, built with Go 1.27.5: no known vulnerability in code that SennitFS uses.
- **`test/cli.sh`** passed: every command except `mount`, with its flags before, between and after the arguments, and with incorrect use, on a cluster of 7 processes on the Mac.
- **`test/samba.sh`** passed: two Samba servers, each on its own mount, with Samba's own client. Files, names, owners and changes are the same on both servers and on the mount. Only the server that a client is connected to knows which files the client has open. Real Windows and macOS clients weren't tested.
- **Getting data back from another cluster**: `go test ./internal/send` loses a cluster and restores its files from snapshots on another, the newest and an older one, and then sends them again. `test/cli.sh` receives with a token that can only read. On 2 January 2027, one of two separate trial clusters on one machine was deleted and restored with the commands in [send.md](send.md#getting-your-data-back): all 201 files were the same.
- **HTTPS with certificates created by SennitFS**: `go test ./internal/app`, and curl against a real server. With one file, curl trusts any server of the cluster, and it refuses another cluster's server and a wrong name. The web UI was tried with its default, which is HTTPS, and with `tls = false`. Browsers weren't tested.
- **`test/s3.sh`** with rclone, passed: a 150 MiB multipart upload, ranges, server-side copy, move, and sync with deletions, with all content compared through the other server.
- **`test/s3clients.sh`** with a cluster of 9 processes and two S3 servers:
  - **AWS command line** (version 2), passed: copies, sync, moves, a pipe, multipart uploads, all five kinds of checksum, signed links, tags, versions, lifecycle rules and policies. What one server wrote was read through the other.
  - **boto3**, passed: the same, and names with special characters, 32 requests at once, and 32 attempts to create the same object, of which only one succeeds.
  - **[Ceph's S3 tests](https://github.com/ceph/s3-tests)**: 280 passed and 452 failed. Most of those that fail need something that SennitFS refuses, such as ACLs, encryption, form uploads or signature version 2. The list is in `test/s3clients/ceph-fails.txt`, with the reasons, and the script reports any failure that isn't in it. Tests that only run with Ceph's shortened days, for lifecycle rules and logging, are left out.
  - They found mistakes that are now fixed: names of metadata were sent with capital letters, conditions on size when deleting several objects were ignored, and a lock could be changed from governance to compliance mode without the right to do so.
- **`internal/nfs/linuxtest/run.sh`**: 336 checks passed over NFSv3, NFSv4.0 and the mount, against the cluster in memory. They cover creating, renaming, partial writes, chown, chmod, locks between servers, `git`, `fio`, and what ordinary users may not do.

Not tested: the mount on a kernel other than OrbStack's, AWS SDKs other than the one for Python, S3 while servers are killed during large uploads, Windows as an NFS client, and Kerberos.

## Limits

Each of these tests failed before the limit was added or fixed.

- **`go test ./internal/wire -run Mux`**: a connection with more requests than may run at once still answers pings, cancels requests, and answers requests that have a lane of their own. A connection that sends more than was agreed is closed, and memory and goroutines stay bounded.
- **`go test ./internal/watch -run TooFarBehind`**: a gateway that is too far behind is told to forget everything. The master repeats this until the gateway confirms it, even if more changes arrive meanwhile, and also when another master takes over.
- **`go test ./internal/mlog -run SlowPromises`**: a takeover works when each master takes almost as long to answer as it may.
- **`go test ./internal/meta -run 'Limited|LongNames'`** and **`./internal/client -run WithoutAnswer`**: the number of answers kept for a session is limited, and a client with one unanswered request waits before it reaches that limit.

## Tags, idle data, disk cache and keys (0.3.0)

All of these tests ran on the Mac in containers, on 30 December 2026:

- **`test/place.sh`** passed: copies are stored where a bucket's rule says, move when the rule changes and when they are idle, and come back when they are read. A master and a chunk server were killed while copies moved, and all content was right. A chunk server killed at that moment can keep copies that no record knows of. They only take up space, and are deleted after `leftover_wait`.
- **`test/cache.sh`** passed: with all chunk servers stopped, a mount read all files from its disk cache, also after a restart. Damaged files in the cache are noticed and fetched again. The cache stays within its size limit.
- **`test/keys.sh`** passed: what each kind of key may and may not do, and that a revoked key is refused.
- **From 0.2.1 to 0.3.0:** 3,004 files were the same after the upgrade. The upgrade was repeated with the build that removes files faster, after 0.2.1 was killed abruptly: 1,501 files were the same.
- **From 0.2.1 to 0.4.0, without 0.3.0:** 3,060 files with hard links, small changes in a 40 MB file and a SQLite database, and a clone of them, had the same content, owners, modes and times after the upgrade. In one run 0.2.1 was stopped normally, in another it was killed abruptly. The files could then be cloned and changed, and 0.2.1 refused to start on that data again.
- **The failure test found a write that was given up too early:** after several failures close together, a client whose receipts had become too old tried five times immediately and then reported an error. No data was lost, as the write had not been acknowledged. Now the client keeps trying for as long as with any other request. The same failures passed after that.

Not tested: very many keys, and moving a running cluster away from the cluster key.

## Removing trees (0.3.0)

`test/remove.sh`, on the Mac in one container with 0.2 ms added to each packet: `rm -rf` of 21,000 small files in 3,161 folders through a mount:

| | Before | Now |
| --- | --- | --- |
| Warm | 218 s, 111 a second | **4.2 s, 5,716 a second** |
| Just after mounting | not run | 4.9 s |
| While another mount reads the same files | not run | 6.6 s |

Copying with rsync is as fast as before: 5.53 s against 5.55 s for 30,000 files, the mean of five runs each.

The table shows one run each. A real network has less delay than this, so the gain is smaller there. Another mount that looked immediately afterwards found the folder gone each time. With the active master killed in the middle, `rm` finished without an error and everything was gone.

Tests also cover a machine that is cut off while it removes files (it doesn't remove what others wrote meanwhile), lost answers, names that are used again, and random removing by two clients while masters change. The rules were broken one at a time (`test/mutate-holds.sh`), and the tests noticed.

### All at once (0.11)

The same script, run on 2 January 2027, also times `sennit remove`, for 21,000 files in 3,161 folders. Times are in seconds, lower is better, from one run:

| | Until the folder is gone | Until all in it is deleted |
| --- | --- | --- |
| `rm -rf` | 2.6 to 3.0 | the same |
| `sennit remove` | **0.06** | 1.1, in the background |
| The same, for a folder that is also in a snapshot | 0.11 | 2.7 |
| The same, with the active master killed right after | 0.08 | 5.1 |

Another mount no longer showed the folder 0.02 to 0.03 s later. The snapshot still had all files. Tests also cover open files, files with a second name elsewhere, clones that are still being filled, a bucket that is deleted right after, and random changes with snapshots and clones.

## The rest

`go vet` is clean, and all unit tests pass with the race detector. The web UI was tried in one browser against a running cluster: sign-in, overview, buckets and users were looked at. Making changes in the web UI was tested against the cluster in memory, not by hand on a running one. The new look was checked in light and dark mode and at a phone's width with made-up figures (`go run ./internal/ui/demo`). Its counters were checked on a real cluster: for 300 MB written with 3 copies and read once, they showed 600 MB written, 300 copied and 300 read.

**Alerts and metrics** were tested on one machine only. Delays, problems that come and go, and which message is sent when were tested with a simulated clock. Email was sent to a small mail server in the tests, with STARTTLS, TLS and neither, a wrong password, an untrusted certificate and a server that doesn't respond; no real mail server or chat was tested. In another test with three masters, a chunk server and then the active master are stopped, and then all masters: each problem is reported once, and once more when it is over. In the tests, metrics are read back by a strict reader of the format, not by Prometheus itself.

## How to run them

All but the first four need Docker. They use their own containers and remove them afterwards.

| Command | What it does |
| --- | --- |
| `go test -race ./...` | Unit tests, a simulation of the masters' log, S3 with rclone if it is installed |
| `test/cli.sh` | Every command except `mount`, on a small cluster of its own |
| `test/keys.sh` | A key for each part: what mounts and S3 servers limited to some buckets can't do, also with requests made by hand, and what a revoked key can still do |
| `test/rotate.sh` | Changes the cluster key of a running cluster |
| `test/mutate-mlog.sh` | Breaks each safety rule of the log in turn, to check that a test notices |
| `test/journal.sh` | Kills the mount that SQLite and MariaDB write on, alone and together with a chunk server or master, and has the databases checked on another mount |
| `test/mutate-journal.sh` | Breaks each rule of files' journals, to check that the tests notice |
| `test/mutate-ahead.sh` | The same for working on changes ahead, and for the records that masters keep in memory |
| `test/mutate-holds.sh` | The same for the rules by which a mount creates files in its own memory |
| `test/mutate-sync.sh` | The same for the locks that a mount grants without asking a master |
| `test/fault/run.sh 8 4 -chunks 4` | **The failure test:** 8 runs, 4 at once. Real processes are killed, paused, cut off and brought back with old data during writes |
| `test/kernel.sh` | What the kernel caches for a mount: changes by another mount, 20,000 random changes, a pulled cable, a hung mount, a killed master |
| `go run ./test/clients` | How fast changes are with up to 1,000 clients connected, and with some that hang |
| `test/locks.sh` | Locks between two mounts, while the active master is killed, and after a mount that holds a lock is killed |
| `test/network.sh` | Three machines on two networks: which data uses which network, with the second one down, and after a lost disk |
| `test/balance.sh` | Rebalancing: a server and a disk added, a limit reduced, a disk drained, with the active master and a chunk server killed meanwhile |
| `test/place.sh` | Copies placed by tags: rules change, old chunks are archived and come back, copies share a server and are separated again, with the active master and a chunk server killed meanwhile |
| `test/full.sh` | Full disks of chunk servers, masters and a mount's cache, one after another and all together, with SQLite, kills and restarts meanwhile, and that deleting frees space |
| `test/cache.sh` | A disk cache that two mounts share: read with all chunk servers stopped, pruned, damaged, and with its disk full |
| `test/db.sh` | How fast MariaDB, SQLite and small synced writes are on a mount, and that nothing is lost when they are killed |
| `test/read.sh` | How fast small random reads, a large file and many small files are with nothing cached, over a network with a delay |
| `test/sync.sh` | Small synced writes and databases with a delay on the network, and how long each kind of request took |
| `test/db-one.sh` | The same in one folder, also on the mount of a real cluster |
| `test/copies.sh` | Copies created after the write, with a chunk server down and the active master killed |
| `test/masters.sh` | A cluster that starts as one process, grows to three machines, loses the first permanently, and shrinks again, with files written the whole time |
| `test/s3clients.sh` | The AWS command line, boto3 and Ceph's S3 tests, on a cluster of its own. Downloads them into container images |
| `test/two.sh` | Two clusters on one machine, also a Mac: sending to an empty bucket, to one that was sent to before, and to one with other files in it, and how much space that takes there. Snapshots attacked over S3. All masters lost and rescued from a file, and again from chunk servers. Needs rclone |
| `test/rescue.sh` | All masters lost permanently, and the cluster started again from a copy of the metadata |
| `test/promote.sh` | One of two masters lost while files are written, and the cluster continued with the other |
| `test/mutate-rescue.sh` | Breaks each rule of the rescue in turn, to check that a test notices |
| `test/clone.sh` | Who may do what with `sennit clone` |
| `test/whole.sh` | How long `sennit clone` of a whole folder takes, and using the copy immediately |
| `test/mutate-clone.sh` | Breaks each rule of `sennit clone` in turn, to check that a test notices |
| `test/vm.sh` | Virtual machines with their disks on the mount: killed, failed over, snapshots, clones and live migration. Needs `/dev/kvm` |
| `test/posix.sh` | pjdfstest and fsx with mmap on a mount. Tests that are expected to fail are listed in `test/suites/` |
| `test/same.sh 60 8` | The same random file operations on SennitFS and on an ordinary disk (ext4), by 8 programs for 60 s, each on two mounts in turn. After each operation everything a program can see is compared: results, errors, contents, names, modes, owners, links and times. Before that, `test/ctime.py` checks that the times of new and changed files stay the same when they are saved |
| `test/nfs-suites.sh 4` | The Connectathon tests, pjdfstest and pynfs on the NFS server, over NFSv4.0 (or `3`, without pynfs) |
| `test/nfs.sh 4` | A whole cluster in a container, mounted over NFSv4.0 (or `3`) and used over S3 as well, also during a failover |
| `internal/nfs/linuxtest/run.sh` | The NFS server and the mount in detail, with Linux's kernel |
| `test/limits.sh` | Quotas, permissions over S3 and on the mount, snapshots of a database that is being written to, and sending to another cluster |
| `test/mount.sh` | Two mounts of a whole cluster: one killed, one stopped while in use, and a failover |
| `test/tree.sh FOLDER fuse` | How long it takes to copy a folder in, and to rsync it from there to another folder |

## Virtual machines

`test/vm.sh`, on a Linux server with KVM, in one container: three masters, three chunk servers, two mounts, and 0.1 ms added to each packet. Alpine guests write files, 4 KB blocks and an SQLite database, sync each, and report this to the outside. After each step the image is checked with `e2fsck` and booted, and everything that was synced must be there. The server was also doing other work at the time.

| Tested | What happened |
| --- | --- |
| raw and qcow2 with `cache=none` and `native`, `threads` or `io_uring`, and `writeback` with `threads` | No errors, intact after `kill -9` of qemu |
| `fstrim` in the guest, also while it writes | The space of 300 MB is freed. Before, the mount couldn't create holes and no space was freed |
| Holes, zeros and writes with `O_DIRECT`, 300 steps compared with a model | The same on both mounts |
| A second qemu on the same image, on either mount | Refused |
| qemu or the mount killed with `kill -9` | Nothing synced was missing. Another mount could open the image after 48 to 60 s |
| The active master killed, or frozen | No errors, the longest wait 3.7 to 5.1 s |
| Each chunk server killed | No errors, the longest wait 0.1 to 0.7 s, once 2.3 s |
| All three machines restarted one after another | No errors, the longest wait 0.14 and 0.17 s |
| A snapshot while the guest writes | Created in about 0.1 s; a guest started from it was intact, with everything synced before the snapshot |
| `sennit clone` of a stopped and a running image | 0.04 to 0.15 s; the guests were independent |
| Live migration between two mounts, three times each | 1.7 to 2.1 s, the guest was paused for 28 to 55 ms |

`go test ./internal/nfs -run Holes` compares holes with a model, with journals, lost locks and snapshots. Four of the rules for holes are in `test/mutate-journal.sh`, and the tests noticed each when it was broken.

**The first 4 KB reads** of a file just written, with nothing in the mount's memory, were slow, because the chunk server read all of each chunk to calculate its checksums. Now it calculates them when it stores the chunk. In two runs each, alternating, with 800 reads one at a time, it reached 217 and 230 reads a second before, and 1,023 and 1,036 after (higher is better).

**Not tested:** a real power cut, Windows guests, libvirt, guests on several real machines, and days of use.

## A new version, one machine at a time

- **`test/upgrade.sh`** passed, on a Linux server in one container. Three machines, each with a master and a chunk server, were upgraded from 0.5 to a build that calls itself 0.6 and is otherwise the same. Meanwhile programs wrote and read through a mount: synced files, changes of 4 KB, random reads and an SQLite database. Nothing failed, and everything was there afterwards. The longest wait was 0.3 to 0.5 s in four runs. It was 2.3 s before the active master was changed to hand over its role.
- **`go test ./internal/master -run HandOver`**: the active master hands over 74 times in 12 s, while one client writes and two clients that keep data in memory read. In 314,000 reads none was older than what had been acknowledged, and the longest write took 61 ms. If the next master is told something that doesn't match the log, it waits, as it should.

- **From 0.5 to 0.6, with everything stopped in between**, as those two versions don't work together: 1,200 files of up to 60 KB, a 60 MB file with small changes in it, a hard link and a symbolic link had the same content, owners, modes and times. 0.5 then refused to start on the data of 0.6.

- **From 0.6.0 to 0.7.0**, the first two versions that work together and really differ (0.7 has new entries in the log): `test/upgrade.sh` with the 0.6.0 binary. Nothing failed, all of 1,405 files, 4,003 changed places and 3,391 database rows were right afterwards, and the longest wait was 0.56 s. The mount stayed on 0.6 and kept working. 0.6 then refused to start on the data of 0.7.
- **The same on three real servers**, one after another, while a mount with 0.6 wrote with syncs, read the data back and compared old files: in 30,605 rounds none failed or differed, and the longest took 0.17 s.

## The API

- **`test/api.sh`** passed on 1 January 2027: three machines in one container, each with a web UI server with HTTPS. What one server was told, the others had. Tokens, read-only users, replaced tokens and removed rights worked as described in [API](api.md), also after all three were restarted. Given the 0.9.2 binary, it upgrades a cluster from that version first, and that passed too: nobody can get access to the API until all machines have the new version.
- **`go test ./internal/ui -run Description`** compares the reference with the server: every path and method, and every field of the answers and of users. It doesn't compare the explanations.
- **The reference in a browser:** it was looked at in light and dark and at the size of a phone. It loaded nothing from another server.

## SSDs and hard drives together

This was tested on 1 January 2027, on three real servers with an SSD each, two of them with a USB hard drive as well. [The four kinds of bucket](tags-and-archiving.md#four-kinds-of-bucket-with-ssds-and-hard-drives) were used side by side, with 400 to 600 MB in each. Copies meant for SSDs were stored only on SSDs, and copies meant for hard drives only on hard drives. Data that wasn't written for a minute moved to the hard drives after the next scan of all chunks, and back with `sennit promote`. All content was right, by checksum. A server that was started without its hard drive reported that disk, wrote nothing to the empty folder, and used the disk again once it was mounted. `test/place.sh` does most of this in a container, with masters and servers killed meanwhile.

For the first 600 MB, both hard drives together were about half as fast as the SSDs. Both hard drives were then drained, removed and added back while the cluster ran: 1,600 chunks moved off each in 40 seconds, and all 550 files were right without the drives. Not tested: a hard drive that is pulled out while it is written to, and large amounts of data moving for hours.

## The Debian package

`task deb`, then `sh test/deb.sh`: both packages are installed and purged on Debian 12 in a container, without systemd. They refuse a downgrade and refuse to skip a version, and leave running services unchanged.

Tested by hand on 1 January 2027, on Ubuntu 26.04 (arm64) in a virtual machine with one server: a new cluster with the example's settings, a mount as a service, both killed with `kill -9` and restarted automatically, two upgrades to trial builds of 0.10 and 0.11 during which the server and the mount kept working, a reboot, and removing and reinstalling the package with the files still there. Three machines were set up and upgraded [with Ansible](ansible.md). The package also runs on three real servers (amd64).

- **Ubuntu automatically restarts services** after an upgrade (`needrestart`). This would have affected all machines at once, and mounts in use. The package now prevents this for its own services.
- **`sync FILE` on Ubuntu 26.04 doesn't sync that file**, but reports success: see [mount](mount.md#linux).

## macOS as an NFS client

This was tested on 31 December 2026, in a virtual machine with macOS 27.3.1. Three masters, three chunk servers and the NFS server ran in the same virtual machine, mounted from `127.0.0.1`. Four programs wrote 4,000 bytes at a time with `fsync`, two to new files and two to a file they kept open.

A Mac with macOS 27.2.1 had crashed in such a test. The crash report shows that the driver used a write's buffer after giving it back. A virtual machine lacks the memory check that turned this into a crash, so the driver's own trace points were read instead. They show each time the driver does this.

| Mount | What happened to the servers | Buffer used after it was given back | Longest wait | Synced data missing |
| --- | --- | ---: | ---: | ---: |
| `soft`, 4.0 | NFS server dead for 22 s | **181 times** | programs got errors | not checked |
| `soft`, 4.0 | NFS server frozen for 25 s | 0 | programs got errors | not checked |
| usual, 4.0 | active master killed | 0 | 4.2 s | 0 |
| usual, 4.0 | NFS server dead for 22 s | 0 | 25.0 s | 0 |
| usual, 4.0 | NFS server frozen for 25 s | 0 | 25.0 s | 0 |
| usual, 3 | NFS server dead for 22 s | 0 | 25.0 s | 0 |
| usual, 4.0 | dead, then `umount -f` | **2 times in each of 4 runs** | | |
| usual, 4.0 | frozen, then `umount -f` | 0 | | |

A planned restart of an active master delayed writes by at most 0.1 s. That run was not traced.

Locks between programs worked over 4.0, and three programs writing to one SQLite database lost nothing. A program that opens a file twice gets the same `flock` twice: macOS doesn't distinguish between the two over NFS.

## A mount on macOS through macFUSE

This was tested on 1 January 2027, in the same kind of virtual machine, with a trial build that isn't part of SennitFS. macFUSE 5.5.0 can work without a kernel extension there, through Apple's FSKit. It must be installed and then allowed in the System Settings. The test used 2,000 small files, 15 MB in total. The table shows two runs each, in seconds; lower is better.

| | macFUSE with FSKit | NFS |
| --- | ---: | ---: |
| Copy 2,000 small files in | 11.0 and 12.5 | **7.0 and 6.2** |
| `rsync` them again over the same files | 14.1 and 14.4 | **12.0 and 11.9** |
| `ls -lR` of them | 2.0 and 2.0 | **0.04 and 0.04** |
| Read them | 1.9 and 1.9 | **0.8 and 0.8** |
| Delete them | 2.7 and 2.7 | **1.7 and 1.7** |

- **The time is lost in FSKit and macFUSE.** Asking again for the same file's attributes takes 0.07 ms. With NFS it takes 0.002 ms, because macOS caches the attributes itself there.
- **The macFUSE mount is robust:** with all servers frozen, programs waited and continued afterwards. `umount -f` worked during that time, and so did killing the mount in the middle of a copy.

So NFS remains the way to use SennitFS on a Mac.
