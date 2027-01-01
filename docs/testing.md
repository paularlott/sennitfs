# What was tested

All on one Mac (18 cores), in December 2026, with Linux in containers (OrbStack). What was done on real servers is said to be. **Not tested: a real power cut, days of use, terabytes, or more than 10 million files.**

Another session tried commit `9bd83f3` on three servers: the active master was cut off 24 times (91,954 files) and killed 4 times (18,957 files), and no file was lost. With `3743ff0` it was killed 12 times while a mount wrote: the longest wait was 4.6 s, and none of 50,439 files was lost or wrong. With `9f7d2d1` the real project was copied four times, about 650,000 files, and all contents were right, but one folder had the wrong time.

## Found on the servers

**A folder with the wrong time**, one in four copies of the real project with `9f7d2d1`. rsync ended without an error, all contents were right, and the folder had the time of the copying instead of its own.

A mount that makes files in its own memory notes when a folder changed last, as the masters don't know yet. When it had noted that for more than 10,000 folders, it dropped all of it, also for folders whose files weren't saved yet. Such a folder seemed to have its old time for a moment. rsync looks at the time at the end and sets it only if it is wrong, so it left it. Then the files were saved, and the folder got the time of that. Now the note is kept until the files are saved.

- Reproduced in a container with 0.2 ms added to each packet, copies of 9,000 to 12,000 small folders: 580 and 105 wrong folders in two copies without the notes, 16, 0 and 13 in three copies with all dropped above 20, and none in 4 copies with the fix.
- With the limit of 10,000 as it was, 4 copies of 9,000 folders and 3 of 24,000 without the delay had none. So this is **very likely, but not proven, what happened on the servers**.
- With the fix, six copies on the servers had no wrong folder. If it really was one in four before, that would still happen by luck in 18 of 100 cases.
- `TestHoldFolderTimeManyFolders` fails without the fix. The mistake is older than `9f7d2d1`: copies made with earlier commits can have it too. Running `rsync -a` again sets such times right.

## Failures on real servers

On 1 January 2027, with 0.8.1 and what became 0.8.2. Three small servers with consumer SSDs, 2.5 Gbit/s between them, each a master and a chunk server, and a fourth machine with a mount. On that eight programs worked all the time: new files with `fsync`, files replaced by renaming, 4 KB written in place, SQLite with both kinds of journal, files never synced, and deletes. What was confirmed was noted, and compared through a fresh mount afterwards.

Disks were image files under device-mapper. So one can be made to fail, to hang, or to stop taking anything at one moment, as when the power goes. **That is close to a real power cut, but not one:** what an SSD does with its own cache isn't in it.

| What was done, under load | Compared | Missing or wrong | Longest wait |
| --- | --- | --- | --- |
| The active server killed, 3 times | 25,041 | 0 | 4.0 s |
| Power cut to one server, 3 times | 27,963 | 0 | 3.8 s |
| **Power cut to all three at the same moment**, `flush_every = "0s"`, 6 times | 3,262 to 5,754 each | 0 of what was synced | |
| The same with the default, `"1s"`, 7 times | 7,500 to 12,000 each | **294 to 877: the last 0.6 to 1 s** | |
| One server and both its disks lost, an empty one put in its place | 48,755 | 0 | 3.7 s |
| A chunk disk, then the active master's disk, hang for 40 s or more (0.8.1) | 14,769 | 0 | 40.9 s for the first, 82 s for the second |
| The same with 0.8.2, 40 s each | 46,522 | 0 | 11.3 s |
| A chunk disk, then the active master's disk, die and are replaced (0.8.1) | 159,895 | 0 | 2.2 s |
| The same with 0.8.2 | 65,134 | 0 | 2.3 s |
| The cluster key changed, twice | 58,679 | 0 | 0.5 s |
| All three masters lose their data, and the cluster starts again from a backup of the metadata. 1.3 million files. Compared is what was confirmed before the backup (0.8.1) | 16,181 | **2,747** | |
| The same with 0.8.2 | 15,358 | 0 | |
| From 0.8.1 to 0.8.2, one server after another | 40,304 | 0 | 0.2 s |

While disks were dead the others filled up, as they were small, and programs were told that there is no room. In the second of these runs a database could not be opened in place after that, as SQLite has to write for it. A copy of it was sound and had all 57,439 rows.

**What the default can cost when all lose power at once.** In 2 of the 5 cuts that were compared fully, an SQLite database that was being written was damaged. In 2 of the 7, files made or replaced in the last second couldn't be read. Files that weren't touched were fine. [What to do about that](production.md#when-the-power-goes-everywhere).

**What was found and put right in 0.8.2:**

- A disk that hangs, instead of failing, stopped all writes for as long as it hung, and no other master took over.
- With a dead disk under the metadata, Pebble tried again a thousand times a second and logged each. Stopping took 90 s, until systemd ended it.
- Reading a file whose content has no copy left waited for ever. It is an error now.
- **`sennit master backup` left out what was only in [journals](journals.md):** the last synced changes of databases and other files being changed in small steps. After a rescue such a database could be damaged. `test/rescue.sh` has one written to during the copy: it fails with 0.8.1.

## The failure test

`test/fault/run.sh`. Each run is a cluster of real processes in one container, each with its own network address. While 12 clients write all the time, one process after another is killed, paused, cut off (both ways, or only one way), or brought back with old or no data.

**What is checked:** every acknowledged write is noted, and its content compared later through another client, during the run and all of them again at the end. Clients also race to create the same name, and only one may win. At the end all masters must have the same state, and with chunk servers each chunk in use must be stored exactly twice, with nothing left over.

| On the code as it is now | |
| --- | --- |
| Runs of 60 s of faults | 24, all passed. 4 had 5 masters, and 4 tested metadata alone |
| **Acknowledged writes lost or wrong** | **0 of 1,030,739** |
| Reads checked by content during the runs | 1,323,361 |
| Races for one name, each won by exactly one | 138,429 |
| Times the active master was cut off | 27, or 39 with those along with something else |
| Longest time without writes after that | usually 4 to 5 s, once 11 s |

Faults: other masters and the active one killed, paused, cut off in one or both directions, brought back with old data (7) or none (7); all masters killed at once (5); chunk servers killed, paused, cut off, brought back with old data (4) or none (8); a disk lost (8); chunks damaged on the disk (1); all chunk servers killed (1).

With 0.9.0, where masters wait for no client, 8 more: all passed, 0 of 332,232 lost. Before that, 80 runs after changes to the mount, for `sennit clone` and for write copies: all passed, 0 of 3,637,172 acknowledged writes lost.

**With 3 copies of which a write waits for 2**, 16 runs with the same faults: all passed, 0 of 783,491 acknowledged writes lost, and at the end each chunk was there exactly 3 times. `test/fault/run.sh 8 4 -chunks 4 -copies 3 -write-copies 2`. `test/copies.sh` also writes with one of three chunk servers down, kills the active master while copies are still to be made, and counts what the writer's machine sends. `test/network.sh` has three machines on two networks. Of 100 MB written with 3 copies, 2 waited for, 201 MB came in over the first and 100 over the second. With the second down it was 302 MB over the first. 302 of 303 MB for a lost disk went over the second. `TestCopyStaysApart` changes a clone, and then its source, in nine ways and clears away what is unused: the other one stayed the same each time. `test/locks.sh` has four programs on two mounts add to one number under a lock, some 30,000 times in all: none was lost with `flock` or `fcntl`, nor when the active master was killed meanwhile. The longest wait was 3 s, and 6 s with the failover. A lock of a mount that was killed was free after 61 s. `TestWriteCopies` has the rules, six of which were broken one at a time, and it noticed each.

**Before the storage was changed** from Badger to packs, Pebble and a log of its own, 75 other runs had 1,059,985 acknowledged writes and lost none. One of them failed because a scan took chunks just written for missing. The scan was put right, not the test.

### What it doesn't cover

- Two failures at once, beyond "all killed" and "active cut off while another is paused".
- Clocks that are wrong.
- Killing leaves what was written with the operating system. **Losing power doesn't, and that was only simulated**, in the tests of the log and of the chunk store. Those of the chunk store cut a pack where it was last flushed, with the index written out.

## The log in simulation

`go test ./internal/mlog`. The masters' log runs on virtual time with a network that loses, delays and repeats messages, and disks that go back in time. Masters are told to take over at random, several at once, so the leader's advice is as bad as can be.

- **Power cuts:** the last of what a master wrote can be gone, on one or on all at once. A write acknowledged must survive any cut of one machine. After a cut of all, the masters must agree again, and only what no disk had may be gone.
- **Masters are added, removed, moved to other addresses and rescued** meanwhile. At most as many lose their data at once as may, in each set that counts.
- 4,000 runs on the present code: 2.3 million changes acknowledged, 10,700 masters added and 7,600 removed, 56,000 take-overs, 26,000 disks lost, 13,500 power cuts of one and 2,000 of all. Nothing was lost that shouldn't be, and each cluster went on at the end.
- **What longer runs found:** some 1 in 4,000 stood still for no reason, and none lost anything. Each cause has a test now, and is described in `docs/design.md`: a change of masters called done when only one knew, a master that had recovered taken for old again, one that came back with its list in another order, one offered a second number after a power cut everywhere, and one that was added while the active master died and never asked.
- **Longer runs with new seeds found four more**, each with a test since: a set that was given up still counted, a master that was being removed got another number too early, a master took itself for new by a message from before its disk was replaced by an old copy (acknowledged changes were lost, once in some 32,000 runs), and one that copied something of a later epoch still listened to the master before. After that, one of 45,000 runs stood still because more masters had forgotten than may (see `docs/design.md`), which the simulation now allows for. The next 45,000, with other seeds, all passed; 3,000 of them had the race detector on.
- **A message isn't delivered any more after the power was cut everywhere.** In one of 10,000 runs one was, seconds later and to a process started since. It brought back changes that had been lost with the power, on one master alone, which then stopped. A real one can't arrive: its connection was to the process before, and nothing it could be in was on. Messages that come late, or twice, after anything else are still part of the simulation.
- `test/mutate-mlog.sh` breaks 40 rules one at a time, and a test notices each.
- **Work done ahead, and records kept in memory:** `TestWorkAhead` compares a state that works ahead with one that does not, also when other entries come in the end. In all tests, each record found in memory is compared with the database. `test/mutate-ahead.sh` breaks 8 rules one at a time, and a test notices each.

## Adding and removing masters

- **`test/masters.sh`** passed, with real processes in a container and files written all along, each checked afterwards. One process with data grows to three masters and three chunk servers, copies are raised, the first machine is destroyed and replaced, and the cluster shrinks to one master again. None of 1,951 files was missing or wrong, and the longest wait was 2.2 s.
- **Data made by 0.1.0** was opened with the same masters, and one was added and one removed. The code for that is gone since the servers run 0.2.0.
- **Not tested:** five masters with real processes, on real networks, and two changes of address at once.

## All masters lost

- **`test/rescue.sh`** passed. A real cluster of three masters and four chunk servers, used through a mount and S3: a copy of the metadata is made, more is written, changed and deleted, all masters' data is deleted, and the cluster is started again from a copy on the chunk servers. All 4,125 files and links were as at the copy: content, owner, mode and time, and so were buckets, S3 users and S3 metadata. It took writes 3 s after the masters started. A chunk server that was away joined with nothing damaged, and an old master's disk was refused.
- **`TestRescue`, `TestRescueDamaged`**: chunk servers that go on running through it, content that was deleted after the copy is noticed and named, chunks from after the copy are kept, and two old masters, a majority, stop. One in eight runs of the log's simulation is a rescued cluster.
- `test/mutate-rescue.sh` breaks 12 rules one at a time, and a test notices each.
- **Found by the container and not by the first unit test:** nobody was active after a rescue, as gossip elects nobody until a majority is ready. Since then a rescued cluster has one master.
- **One million small files** in a container with 4 cores for everything: a copy has 126 MiB and takes 1.3 to 1.8 s. Making files went on at 3,800 to 5,700 a second with one copy after another without a pause, against 4,900 to 6,200 without, as the machine was busy with other tests too. In one round of five it was only 2,000. So a daily copy isn't slowed down on purpose. A rescue took 2.2 s, and a master was active 4 s after they were started.

Not tried: copies between versions of SennitFS, machines that are really apart, more than 2.1 million files, and old masters starting while the new ones can't be reached, which is a known gap.

## Full disks

**`test/full.sh`** passed: a real cluster in a container, each chunk server and master with a small ext4 of its own, filled through a mount, with synced writes, over S3 and by other files. What was acknowledged was compared by checksum each time, and nothing was missing or wrong.

| Tried | Before | Now |
| --- | --- | --- |
| All chunk disks full | Writes and even listing the folder hung for ever | "No space left" at once, S3 answers 507. Reading, deleting and new folders work |
| Files deleted then | Not reached, as listing them hung | Writing works again without a restart |
| A disk filled to the last byte by something else | Two of three chunk servers crashed and didn't start | They run, start, and go on once there is room |
| A small disk beside large ones, draining and repair without room | Writes hung with the large ones nearly full, 2 of 78 files couldn't be read in time, and `status` didn't say why draining stood still | Full only when the large ones are. `status` says what waits, and it goes on by itself |
| Disks of the masters full: one, two, all three | Another took over from one. With two or three writes hung and reading failed, and it didn't go on by itself | Writes fail at once, reading goes on, and so does writing once there is room |
| Chunk server and active master killed while full | Not reached with full chunk disks | Both start, and nothing is missing |
| SQLite, with and without WAL | Both hung, and so did listing the folder | "Database or disk is full". It goes on once there is room, sound and with every row |
| A mount's disk cache full | Worked | Works |

Journals leave room as chunks do since 0.6.0. Before, only chunks did, and many journals could take a disk to its last byte. `TestJournalsLeaveRoom` and `TestJournalWithoutRoom` are for that.

The script sets the waits before deleting to 8 s, and writing worked again 26 to 29 s after files were deleted. With the times set by default (`PARTS=times test/full.sh`) it took 21 minutes after a file of 300 MB was emptied, and 81 minutes after files were deleted.

- **Found by SQLite only:** an unlock that failed for lack of room locked the database for good, and refusing what the kernel saves of mapped memory made it look damaged, though it wasn't.
- **The simulation of the masters' log** fills disks at random moments in half of its runs: 6,000 passed.
- **Not tried:** disks of a real size that were in use for long, other file systems than ext4, MariaDB on a full cluster, and running out of inodes.

## The mount

- **A client in a test cluster** that makes files in its own memory, against others that ask for them at any moment, with answers lost and masters changing: `go test ./internal/clienttest`. `test/mutate-holds.sh` breaks thirty-four rules of this one at a time, and a test notices each.
- **Locks that a mount keeps**, in the same test cluster: clients cut off, sessions ended, answers lost and masters changing, with several programs after one lock, and several clients writing in one piece. `test/mutate-sync.sh` breaks 12 rules one at a time, and a test notices each.
- **`test/locks.sh` found one that no test in memory could:** a lock that went to the other mount right after a write, whose program then read an empty file. The kernel had been told twice that the file changed, the second time while it waited for the new size, and so kept the old one. 9 of 44 runs failed, and none of 240 since.
- **What is dropped from memory and when**: `go test ./internal/client`. It also compares the memory that is counted with what Go really uses: it is 1.1 to 1.2 times as much.
- **`test/mount.sh`** passed, with real processes. A mount killed with `kill -9` while making files lost only ones closed in the last 10 to 11 ms (29 of 8,220, 46 of 18,501 and 34 of 18,585), and none that was synced. With `--sync` it lost none. Stopped while in use, or unmounted at once, none. With the active master frozen while two mounts wrote 33,531 and 35,876 files: no error, none lost, and 4.4 s the longest wait.
- **`test/promises.sh`: what a program was told is safe is there after its mount was killed.** A program asks for safety in 23 ways at once: `fsync` of files and of folders, `O_SYNC`, `msync`, and with them appending, shortening, replacing, removing, renaming, moving, linking, modes, times, and SQLite with four kinds of journal. Each mount is killed right after one of them was told so, in one round with a chunk server killed as well, and in another with the active master. Another mount then looks. It fails with the version before the fix for SQLite's journal in 0.9.0: a file that had been removed was back.
- **It found two faults in 0.9.0 before it was released.** Files that nobody synced could wait for long when a program made them faster than the cluster stored them: with a slowed down cluster, 18,898 of 20,422 were lost with the mount, closed up to 7 s before. Now making more waits as soon as a closed one has waited for 0.1 s, and the same test lost none of 3,896. On three real servers, in two runs and once with the active master killed as well, all 36,770 steps that were safe were there, and of 19,828 files that nobody synced 24 were lost, closed in the last 0.01 s. And a mount that was killed while a file was written through a memory mapping could leave programs hanging, and a new mount as well. That one now gives up after 10 s and says what to do.
- **Killed while it replaced 400 files** again and again, with `kill -9`: each was there afterwards, old or new, and whole. That is part of `test/mount.sh`.
- **Killing the active master while a mount saves** made a save wait 30 s on real servers, with nothing lost. Reproduced here in 4 of 4 containers. After the fix, in 12 kills in 6 containers, the longest wait was 3.2 to 4.3 s, and there is a test that fails without it.
- **`test/tree.sh`** compared copies of up to 400,000 files with the originals. This found one real mistake, since put right: files a little over 32 MiB lost the time that rsync had set.

## Evening out disks

- **`go test ./internal/master`**: the planner on 1,500 random layouts of machines, servers and disks of unequal size. Each move left the copies on different machines, made the disks more even and overfilled none; moving ended, little more was moved than was above the average, and with single copies every layout came out even. The other layouts that stay uneven are those where the machines don't allow more. The master's part is tested against chunk servers that only remember which copies they have: the new copy that can't be read, the kept ones that can't, a master that fails between the two entries, a target that fails, a server restarting, moving switched off, draining a disk.
- **Each safety rule was left out once** and a test failed: reading the new copy back, reading the kept copies, flushing before the old one goes, one copy a machine, counting what is condemned and what arrived, waiting for a restarting server, not filling a drained disk, keeping a drain when a server says hello, leaving a failed target alone, the off switch, and never moving so that the two disks only swap places.
- **`test/balance.sh`** passed: a real cluster in a container with disks of 1 and 2 GB, files written and read all along. A server added while the active master was killed, a disk added while its server was killed, a limit shrunk, evened out when asked, a disk drained while the master was killed and then removed. No write or read failed, all content was right when read anew, and no chunk was left with too few or too many copies.

- **After a restart of a chunk server** (`-run AfterRestart`): what it lost is made again, and if it lost nothing, nothing is copied.
- **With a million copies condemned**, a new plan took 260 ms on a laptop and 2.4 s on a small server, every 5 seconds. Since how much is condemned on each disk is kept, it takes 0.02 ms on the laptop (lower is better; `-bench PlanCondemned`). `go test ./internal/meta -run Leaving`, and the check at the end of many tests, compare what is kept with the sum.

Not tried: large clusters, how long a walk over 100 million chunks takes, and disks of real different sizes without a limit.

## Keys

- **`go test ./internal/meta ./internal/wire ./internal/app`**: every path, command and query has an entry that says who may ask, or the test fails. A key held to one bucket to write and one to read, against all that names a file, folder, upload or bucket, in its own buckets and another's. What it is told of changes, receipts made up or altered, another key's sessions, watchers and file numbers. Certificates of another cluster, signed by themselves, with a changed role or for another public key, and that another version is refused first.
- **`go test ./internal/master -run TestKeys`**: 3 masters and 2 chunk servers over TLS, each with its key. The same with requests made by hand, made up receipts for content that another bucket shares, a master that stops, a key revoked, and a chunk server that is started again without a master.
- **`test/keys.sh`**: a whole cluster of processes in a container, with real mounts and S3 servers: see the head of the file.
- **The failure test** runs with keys of their own for the chunk servers and one for the clients that is held to their bucket (`-keys=false` for the cluster key everywhere).

- **Users and tokens**: `go test ./internal/master -run TestToken`, what a token can do while the user's rights change, over TLS; `go test ./internal/ui`, that who may only look is refused every request that changes something, and what a change does to who is signed in; `test/keys.sh` with a real mount, an NFS server and a web UI.

- **Receipts:** `go test ./internal/meta -run Receipts` makes sure that each request that can bring receipts is looked at, with a limited and an unlimited key. `go test ./internal/master -run Receipts`: copies that repair orders aren't recorded without a chunk server's own receipt.

- **Another cluster key:** `go test ./internal/wire -run "Change|Take"`: who reaches whom at each step, that the old key opens nothing at the end, also not on open connections, that a part which is never idle goes on over new ones, and that a part believes no list of authorities that is old, forged or put together from two. `go test ./internal/master -run ChangeClusterKey` goes through all of it with 3 masters, 2 chunk servers and S3 secrets while files are written. **`test/rotate.sh`** does it as an operator would, in a container: the file copied from machine to machine, each restarted twice, a mount that writes all the time and can't save its key, a key that was away, and gossip going over. 6,700 files were written meanwhile, all right afterwards, and the longest wait of a write was 0.06 s.

**Until 0.7 seven checks in `test/keys.sh` tested nothing**: they expected a command to fail, and it failed because the script called it wrongly. Called rightly, all seven are refused as they should be. (One had to be written anew: it deleted the files of a bucket first, which that user may do.)

Not tried: many keys (each chunk server gets the list of all ids whenever one changes), and moving a real cluster from the cluster key.

## sennit clone

- **`go test ./internal/tree`**, against a cluster in memory: random folders copied over others with and without `--delete` and excludes, while one in four requests or answers is lost; a copy that is stopped again and again and goes on; a source that others change and delete meanwhile, where each copied file was one whole version. No content was read or stored for a copy in the same bucket.
- **As a whole**: `TestWholeRandom` clones folders, and clones of those not filled yet, while two clients make, write, move, link and remove things in all of them, with lost requests and answers in half of the 24 runs, and compares all with a plain model. `test/mutate-clone.sh` breaks the rules one at a time, 12 in all, and each was noticed. The failure test clones its folders too and writes on in one or the other: 3 runs with 900 clones passed, with nothing lost or mixed up. `test/whole.sh` times it.
- **What a user may do**: the rules in `go test ./internal/tree`, and `test/clone.sh` with a real mount: root, ordinary users, a group, sticky and setgid folders, root without capabilities, a user namespace, folders mounted read-only or by themselves, and requests made by hand that go around the command. It found that an answer could have parts of another user's in it, that an owner set just before didn't count, and that several at once ended each other. All three were put right before it was used anywhere. A separate review of the code then found nine more, such as getting at folders hidden from a container and holding a copy up until permissions had changed. Those were put right too, and so was a way around the first of them, by `chroot`. The main ones have tests: `TestChangedMeanwhile`, `TestMountsIn` and parts of `test/clone.sh`.
- **Excludes** were compared with rsync 3 itself. The last long run, 3,370 random patterns, had no difference. Left out of it: `**/***` and patterns with `\/`, which do differ. For rsync `é` is two characters, and here one.
- **`test/mount.sh`** copies files just made through a mount, and compares with a copy by rsync and through a second mount. Eight copies while the active master was frozen and another took over all came out right.

## The disk

**Small changes in large chunks (layers).** `TestLayers*`, `TestFold*`: 1,500 steps of small and large writes, cuts and reads by two clients against a model; six writing one chunk at once with lost answers; folding while others write; folds that come late. Of nine mistakes put in on purpose the tests noticed all. `test/fault/run.sh` writes many small changes too, with 128 KiB chunks: 3 runs passed. `test/db.sh` kills MariaDB and SQLite while they write.

**Compressed chunks** go through the same tests of the chunk store as others: random work against a model, power cuts, killed processes, damage. Half of what `test/fault/run.sh` writes gets smaller. A folder with 110,937 files came back the same.

**A cluster of the version before numbers** was started again with 0.1.0: its data was read, compared and changed. Old and new refused each other, and the old one refused the new one's disks.

**A mount could not be ended, not even by SIGKILL,** if no master was active as it started: it waited in the kernel for its own answer. It is put right, and was tried with no master and with one of three.

Race detection found one mistake in the chunk store that could have ended a chunk server while it compacted. It is put right.

## Test suites

`test/posix.sh` runs pjdfstest (8,798 checks) and, for a minute with mmap on, fsx on a mount. `test/nfs-suites.sh 3` or `4` runs the Connectathon tests (cthon04: basic, general and special, and lock for 4) and pjdfstest through Linux's client, and for 4 pynfs's NFSv4.0 server tests (601 of its 689: those it calls `all`). All on a whole cluster in a container, from pinned commits built into an image (`test/suites/Dockerfile`), in 2 to 3 minutes each. Both take a pattern to run only some, such as `test/posix.sh link`.

What is expected to fail is listed in `test/suites/`, one test a line with its reason. A script fails if anything else fails, if a listed one passes, if a listed one didn't run, or if a suite ran fewer tests than it says it has. A test skipped because one it needs failed counts as failed. The same pjdfstest passes all 8,798 on tmpfs (`SUITES_ON=tmpfs test/posix.sh`), so what fails on SennitFS isn't the environment's doing.

On 30 December 2026, before hard links and special files, the lists held only what SennitFS can't have. fsx passed. Failed: pjdfstest 3,671 on the mount, 3,680 on NFSv3 and 3,684 on NFSv4.0, nearly all for want of special files and hard links; 3 of the Connectathon tests, all for `link`; and 430 of pynfs's, most of them because `OPEN` with a share reservation is refused.

With hard links, special files and what was put right since:

| | Passed | Listed |
| --- | --- | --- |
| pjdfstest on the mount | 8,794 of 8,798 | 4: a folder's link count is 1, as in btrfs |
| pjdfstest on NFSv3 | 8,792 | those, 1 for an open file that the client renames instead of removing it, and 1 for a time that 32 bits don't hold |
| pjdfstest on NFSv4.0 | 8,793 | those 4, and the open file |
| Connectathon tests, NFSv3 and v4.0 | all 30 and 32 | |
| pynfs | 409 of 601 | 181 for share reservations, 8 for Kerberos, 2 for ACLs, 1 open fault |
| those 181 with `pynfs-nodeny` | 148 | 9 that test a share reservation, 3 that a server may do or that is on purpose, and 21 open faults |

`pynfs-nodeny` is a copy of pynfs changed in one line, to send no share denies. Without it most of pynfs stops at its first `OPEN`. The **open faults** are called that in the lists. Most are that an old state number or a wrong sequence number is accepted, which the clients of Linux and macOS don't send but after a broken connection. One can be noticed: the locks of an NFSv4 client that died are freed after 270 seconds, and not after 90 when another wants them.

**What the suites found:** over NFSv4.0 a file's owner who had taken their own right to write away could still empty it with `O_TRUNC`, since the server didn't look what the file had been opened for. Requests in several fragments were refused, which no kernel's client sends. Closing a file left its locks. All three have tests in `internal/nfs` or go-nfs.

**`chmod/00.t` fails now and then on the mount** (seen once, checks 88 and 92). A file or folder made in memory shows the client's time as its change time (ctime), and gets the master's when it is saved, about 11 ms later. The test sees it when a second ends in between. It isn't in the list, as it mostly passes.

## Versions, locks, lifecycle rules, tags and policies

On one Mac, with the cluster in memory unless it says otherwise.

- **A random model** (`TestVersionsModel` and others in `internal/meta`): puts, deletes, uploads, tags, locks, snapshots, clones, renames and writes as a mount makes them, days that pass, and rules, against a simple model in Go. After each step what S3 lists, what a mount sees, the sizes, and how often each chunk is used must be equal.
- **Three real masters** (`TestLifecycle` in `internal/master`): rules are carried out while the active master is stopped, a clone is being filled, a mount holds the folder, and after a rescue.
- **Over HTTP with AWS's signature** (`internal/s3`): every operation, what is refused, versions read while they are replaced, requests repeated after a lost answer, and policies with users, admins, and without a key. rclone's versions, `backend versioning` and `cleanup-hidden` as well.
- **Fuzzing**, a minute each: the XML of all settings (1.45 million inputs), policies (9.8 million), and patterns with `*` and `?` against Go's regular expressions. Nothing was found.
- **Not tested:** the AWS command line and SDKs, Terraform, years that really pass, a bucket with millions of old versions, and the test with real failures (`test/fault/run.sh`) since these were built.

## S3 and NFS

- **`test/nfs.sh`**, NFSv3 and v4.0, passed. A whole cluster, both NFS servers mounted by Linux: files written over one protocol read over the other, uid, gid and mode kept, renames, a few bytes changed inside a file. Then writing through both servers while the active master is paused for 15 s and a chunk server for 10 s: no write failed, and all of them were right through the other server and over S3.
- **`govulncheck`** on 28 December 2026, built with Go 1.27.5: no known vulnerability in code that SennitFS uses.
- **`test/cli.sh`** passed: every command but `mount`, with its flags before, between and after, and wrong use, on a cluster of 7 processes on the Mac.
- **`test/samba.sh`** passed: two Samba servers, each on a mount of its own, with Samba's own client. Files, names, owners and changes are the same on both and on the mount. Who has a file open is known only to the server they are on. Real Windows and macOS clients weren't tried.
- **HTTPS with certificates made here**: `go test ./internal/app`, and curl against a real server: it trusts any server of the cluster by one file, and refuses another cluster's and a wrong name. Browsers weren't tried.
- **`test/s3.sh`** with rclone, passed: 150 MiB multipart upload, ranges, server-side copy, move, sync with deletions, all content compared through the other server.
- **`internal/nfs/linuxtest/run.sh`**: 336 checks passed over NFSv3, NFSv4.0 and the mount, against the cluster in memory. Create, rename, partial writes, chown, chmod, locks between servers, `git`, `fio`, and what ordinary users may not do.

Not tried: the mount on another kernel than OrbStack's, the AWS command line and SDKs, Windows as an NFS client, Kerberos.

## Limits

Each of these failed before the limit was there or was put right.

- **`go test ./internal/wire -run Mux`**: a connection with more requests than may run at once still answers pings, cancels and what has a lane of its own. One that sends more than was agreed is ended, and memory and goroutines stay bounded.
- **`go test ./internal/watch -run TooFarBehind`**: a gateway too far behind is told to forget everything. A change is acknowledged only once it has, although more changes come meanwhile, and also when another master takes over.
- **`go test ./internal/mlog -run SlowPromises`**: taking over works when each master takes almost as long to answer as it may.
- **`go test ./internal/meta -run 'Limited|LongNames'`** and **`./internal/client -run WithoutAnswer`**: how many answers are kept for a session, and that a client with one request unanswered waits before it gets there.

## Tags, idle data, disk cache and keys (0.3.0)

All on the Mac in containers, on 30 December 2026:

- **`test/place.sh`** passed: copies lie where a bucket's rule says, move when it changes and when they are idle, and come back when read. A master and a chunk server were killed while they moved, and all content was right. A chunk server killed then can keep copies that no record knows of. They only take space, and go after `leftover_wait`.
- **`test/cache.sh`** passed: with all chunk servers stopped, a mount read all files from its disk cache, also after a restart. Damaged files in it are noticed and fetched again. It keeps to its size.
- **`test/keys.sh`** passed: what each kind of key may and may not do, and that a revoked one is refused.
- **From 0.2.1 to 0.3.0:** 3,004 files were the same after it. Again with the build that removes faster, after 0.2.1 was killed hard: 1,501 files were the same.
- **From 0.2.1 to 0.4.0, without 0.3.0:** 3,060 files with hard links, small changes in a 40 MB file and a SQLite database, and a clone of them, had the same content, owners, modes and times after it. Once 0.2.1 was stopped, once killed hard. They could then be cloned and changed, and 0.2.1 refused to start on that data again.
- **The failure test found a write given up too early:** after several failures close together, a client whose receipts had become too old tried five times at once and then reported an error. No data was lost, as the write had not been acknowledged. Now it goes on for as long as any other request. The same failures passed after that.

Not tried: very many keys, and moving a running cluster off the cluster key.

## Removing trees (0.3.0)

`test/remove.sh`, on the Mac in one container with 0.2 ms added to each packet, `rm -rf` of 21,000 small files in 3,161 folders through a mount:

| | Before | Now |
| --- | --- | --- |
| Warm | 218 s, 111 a second | **4.2 s, 5,716 a second** |
| Just after mounting | not run | 4.9 s |
| While another mount reads the same files | not run | 6.6 s |

Copying with rsync is as fast as before: 5.53 s against 5.55 s for 30,000 files, the mean of five runs each.

One run each for the table. A real network has less delay than this, so there the gain is smaller. Another mount that looked at once found the folder gone each time. With the active master killed in the middle, `rm` ended well and all was gone.

Tests also cover: a machine that is cut off while it removes doesn't remove what others wrote meanwhile, lost answers, names used again, and random removing by two clients while masters change. Breaking the rules one at a time (`test/mutate-holds.sh`) was noticed by the tests.

## The rest

`go vet` is clean, and all unit tests pass with the race detector. The web UI was tried in one browser against a running cluster: sign-in, overview, buckets and users were looked at. Its changes were tested against the cluster in memory, not by hand on a running one. The new look was checked in light and dark and at a phone's width with made-up figures (`go run ./internal/ui/demo`), and its counters on a real cluster: for 300 MB written with 3 copies and read once they said 600 MB written, 300 copied and 300 read.

**Alerts and metrics** were tested on one machine only. Delays, coming and going, and what is said when were tested with a made-up clock. Email was sent to a small mail server in the tests, with STARTTLS, TLS and neither, a wrong password, a certificate nobody vouches for and a server that says nothing; no real mail server or chat was tried. With three masters, a chunk server and then the active master are stopped, and then all masters: each thing is told once, and once when it is over. Metrics are read back by a strict reader of the format in the tests, not by Prometheus itself.

## How to run them

All but the first four need Docker. They use containers of their own and remove them.

| Command | What it does |
| --- | --- |
| `go test -race ./...` | Unit tests, a simulation of the masters' log, S3 with rclone if it is installed |
| `test/cli.sh` | Every command but `mount`, on a small cluster of its own |
| `test/keys.sh` | A key for each part: what mounts and S3 servers held to some buckets can't do, also with requests made by hand, and what is left of a revoked key |
| `test/rotate.sh` | Another cluster key for a running cluster |
| `test/mutate-mlog.sh` | Breaks each safety rule of the log in turn, to see that a test notices |
| `test/journal.sh` | Kills the mount that SQLite and MariaDB write on, alone and with a chunk server or master, and has them checked on another |
| `test/mutate-journal.sh` | Breaks each rule of files' journals, to see that the tests notice |
| `test/mutate-ahead.sh` | The same for working on changes ahead, and for the records that masters keep in memory |
| `test/mutate-holds.sh` | The same for the rules by which a mount makes files in its own memory |
| `test/mutate-sync.sh` | The same for the locks that a mount gives out by itself |
| `test/fault/run.sh 8 4 -chunks 4` | **The failure test:** 8 runs, 4 at once. Real processes are killed, paused, cut off and brought back with old data during writes |
| `test/kernel.sh` | What the kernel keeps of a mount: changes by another mount, 20,000 at random, a pulled cable, a hung mount, a killed master |
| `go run ./test/clients` | How fast changes are with up to 1,000 clients connected, and with some that hang |
| `test/locks.sh` | Locks between two mounts, while the active master is killed, and after a mount that has one is |
| `test/network.sh` | Three machines on two networks: what goes over which, with the second one down, and after a lost disk |
| `test/balance.sh` | Chunks moving: a server and a disk added, a limit shrunk, a disk drained, with the active master and a chunk server killed meanwhile |
| `test/place.sh` | Copies by tags: rules change, old chunks are archived and come back, copies share a server and part, with the active master and a chunk server killed meanwhile |
| `test/full.sh` | Disks of chunk servers, masters and a mount's cache that are full, one after another and all together, with SQLite, kills and restarts meanwhile, and that deleting gives room back |
| `test/cache.sh` | A disk cache that two mounts share: read with all chunk servers stopped, pruned, damaged, and its disk full |
| `test/db.sh` | How fast MariaDB, SQLite and small synced writes are on a mount, and that nothing is lost when they are killed |
| `test/read.sh` | How fast small reads here and there, a large file and many small files are with nothing cached, over a network with a delay |
| `test/sync.sh` | Small synced writes and databases with a delay on the network, and how long each kind of request took |
| `test/db-one.sh` | The same in one folder, also on the mount of a real cluster |
| `test/copies.sh` | Copies made after the write, with a chunk server down and the active master killed |
| `test/masters.sh` | A cluster that begins as one process, grows to three machines, loses the first for good, and shrinks again, with files written all along |
| `test/two.sh` | Two clusters on one machine, also a Mac: sending to an empty bucket, one sent to before, and one with other files in it, and how much room that takes there. Snapshots attacked over S3. All masters lost and rescued from a file, and again from chunk servers. Needs rclone |
| `test/rescue.sh` | All masters lost for good, and the cluster started again from a copy of the metadata |
| `test/mutate-rescue.sh` | Breaks each rule of that in turn, to see that a test notices |
| `test/clone.sh` | Who may do what with `sennit clone` |
| `test/whole.sh` | How long `sennit clone` of a whole folder takes, and using the copy at once |
| `test/mutate-clone.sh` | Breaks each rule of that in turn, to see that a test notices |
| `test/vm.sh` | Virtual machines with their disks on the mount: killed, failed over, snapshots, clones and live migration. Needs `/dev/kvm` |
| `test/posix.sh` | pjdfstest and fsx with mmap on a mount. What is expected to fail is listed in `test/suites/` |
| `test/nfs-suites.sh 4` | The Connectathon tests, pjdfstest and pynfs on the NFS server, over NFSv4.0 (or `3`, without pynfs) |
| `test/nfs.sh 4` | A whole cluster in a container, mounted over NFSv4.0 (or `3`) and used over S3 as well, also during a failover |
| `internal/nfs/linuxtest/run.sh` | The NFS server and the mount in detail, with Linux's kernel |
| `test/limits.sh` | Quotas, permissions over S3 and on the mount, snapshots of a database that is being written to, and sending to another cluster |
| `test/mount.sh` | Two mounts of a whole cluster: one killed, one stopped in use, and a failover |
| `test/tree.sh FOLDER fuse` | Times copying a folder in, and rsync from there to another |

## Virtual machines

`test/vm.sh`, on a Linux server with KVM, in one container: three masters, three chunk servers, two mounts, 0.1 ms added to each packet. Alpine guests write files, 4 KB blocks and an SQLite database, sync each, and say so to the outside. After each step the image is checked with `e2fsck` and booted, and all that was synced has to be there. The server had other work to do meanwhile.

| Tried | What happened |
| --- | --- |
| raw and qcow2 with `cache=none` and `native`, `threads` or `io_uring`, and `writeback` with `threads` | No errors, sound after `kill -9` of qemu |
| `fstrim` in the guest, also while it writes | Room for 300 MB is given back. Before, the mount couldn't make holes and nothing was |
| Holes, zeros and writes with `O_DIRECT`, 300 steps against a model | The same on both mounts |
| A second qemu on the same image, on either mount | Refused |
| qemu or the mount killed with `kill -9` | Nothing synced was missing. Another mount could open the image after 48 to 60 s |
| The active master killed, or frozen | No errors, the longest wait 3.7 to 5.1 s |
| Each chunk server killed | No errors, the longest wait 0.1 to 0.7 s, once 2.3 s |
| All three machines restarted one after another | No errors, the longest wait 0.14 and 0.17 s |
| A snapshot while the guest writes | Taken in about 0.1 s; a guest from it was sound, with all synced before it |
| `sennit clone` of a stopped and a running image | 0.04 to 0.15 s; the guests were independent |
| Live migration between two mounts, three times each | 1.7 to 2.1 s, the guest stood still for 28 to 55 ms |

`go test ./internal/nfs -run Holes` compares holes with a model, with journals, lost locks and snapshots. Four rules of it are in `test/mutate-journal.sh`, and each was noticed when broken.

**The first 4 KB reads** of a file just written, with nothing in the mount's memory, were slow, as the chunk server read all of each chunk to make its checksums. It makes them now as it stores the chunk. Two runs each, in turn, 800 reads one at a time: 217 and 230 a second before, 1,023 and 1,036 after (higher is better).

**Not tested:** a real power cut, Windows guests, libvirt, guests on several real machines, and days of use.

## A new version, one machine at a time

- **`test/upgrade.sh`** passed, on a Linux server in one container. Three machines, each with a master and a chunk server, went from 0.5 to a build that calls itself 0.6 and is otherwise the same, while programs wrote and read through a mount: synced files, changes of 4 KB, random reads and an SQLite database. Nothing failed and all was there afterwards. The longest that anything waited was 0.3 to 0.5 s in four runs. Before the active master handed over it was 2.3 s.
- **`go test ./internal/master -run HandOver`**: the active master hands over 74 times in 12 s, while one client writes and two that keep things in memory read. In 314,000 reads none was older than what had been acknowledged, and the longest write took 61 ms. Being told something that doesn't fit the log makes the next one wait, as it should.

- **From 0.5 to 0.6, with everything stopped in between**, as those two don't work together: 1,200 files of up to 60 KB, a 60 MB file with small changes in it, a hard link and a symbolic link had the same content, owners, modes and times. 0.5 then refused to start on the data of 0.6.

- **From 0.6.0 to 0.7.0**, the first two versions that work together and really differ (0.7 has new entries in the log): `test/upgrade.sh` with the 0.6.0 binary. Nothing failed, all of 1,405 files, 4,003 changed places and 3,391 database rows were right afterwards, and the longest that anything waited was 0.56 s. The mount stayed on 0.6 and went on. 0.6 then refused to start on the data of 0.7.
- **The same on three real servers**, one after another, while a mount of 0.6 wrote with syncs, read back and compared old files: 30,605 rounds, none failed or different, the longest 0.17 s.

## SSDs and hard drives together

On 1 January 2027, on three real servers with an SSD each, two of them with a USB hard drive as well: [the four kinds of bucket](tags-and-archiving.md#four-kinds-of-bucket-with-ssds-and-hard-drives) side by side, with 400 to 600 MB in each. Copies for SSD went only there, and for hard drives only there. What wasn't written for a minute moved to the hard drives after the next look through all chunks, and back with `sennit promote`. All content was right, by checksum. A server started without its hard drive reported that disk, wrote nothing in the empty folder, and went on with it once it was mounted. `test/place.sh` does most of this in a container, with masters and servers killed meanwhile.

On the first 600 MB both hard drives together were about half as fast as the SSDs. Both hard drives were then emptied, taken out and put back while the cluster ran: 1,600 chunks each left in 40 seconds, and all 550 files were right without them. Not tried: a hard drive that is pulled out while it is written to, and large amounts moving for hours.

## The Debian package

`task deb`, then `sh test/deb.sh`: both packages are installed and purged on Debian 12 in a container, without systemd. They refuse to go back or to leave out a version, and leave what runs as it was.

By hand on 1 January 2027, on Ubuntu 26.04 (arm64) in a virtual machine with one server: a new cluster with the example's settings, a mount as a service, both killed with `kill -9` and back by themselves, two upgrades to trial builds of 0.10 and 0.11 during which the server and the mount went on, a reboot, and removing and installing again with the files still there. Three machines were set up and upgraded [with Ansible](ansible.md). It runs on three real servers (amd64) as well.

- **Ubuntu restarts services by itself** after an upgrade (`needrestart`), which would have hit all machines at once, and mounts in use. The package now forbids that for its own.
- **`sync FILE` of Ubuntu 26.04 doesn't sync that file**, and reports success: [mount](mount.md#linux).

## macOS as an NFS client

On 31 December 2026, in a virtual machine with macOS 27.3.1. Three masters, three chunk servers and the NFS server ran in it as well, mounted from `127.0.0.1`. Four programs wrote 4,000 bytes at a time with `fsync`, two to new files and two to one kept open.

A Mac with macOS 27.2.1 had crashed in such a test. The crash report shows that the driver used a write's buffer after giving it back. A virtual machine lacks the memory check that turned this into a crash, so the driver's own trace points were read instead. They show each time it does this.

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

An active master restarted as planned held writes up for at most 0.1 s. That run was not traced.

Locks between programs held over 4.0, and three programs writing to one SQLite database lost nothing. A program that opens a file twice gets the same `flock` twice: macOS doesn't tell the two apart over NFS.

## A mount on macOS through macFUSE

On 1 January 2027, in the same kind of virtual machine, with a trial build that isn't in the program. macFUSE 5.5.0 can do without a kernel extension there, through Apple's FSKit. It has to be installed and then allowed in the System Settings. 2,000 small files are 15 MB. Two runs each, seconds, less is better.

| | macFUSE with FSKit | NFS |
| --- | ---: | ---: |
| Copy 2,000 small files in | 11.0 and 12.5 | **7.0 and 6.2** |
| `rsync` them again over the same | 14.1 and 14.4 | **12.0 and 11.9** |
| `ls -lR` of them | 2.0 and 2.0 | **0.04 and 0.04** |
| Read them | 1.9 and 1.9 | **0.8 and 0.8** |
| Delete them | 2.7 and 2.7 | **1.7 and 1.7** |

- **The time is lost in FSKit and macFUSE.** Asking again for the same file's attributes takes 0.07 ms, and with NFS 0.002 ms, as macOS keeps those itself there.
- **It is robust:** with all servers frozen programs waited and went on afterwards. `umount -f` meanwhile worked, and so did killing the mount in the middle of a copy.

So NFS stays the way for a Mac.
