# Design: sending small overwrites straight to the chunk servers

## Why

Without journals, a program that writes 4 KB and waits until it is safe waits for two round trips over the network: from the mount to the active master and back, and from there to another master and back. When the mount sends the change straight to the chunk servers, to all of them at the same time, it is **one round trip**. What this gains is in [benchmarks.md](benchmarks.md).

## How

When a mount keeps changing a file in small steps, the file gets a **journal**: a list of changes, kept on as many chunk servers as the bucket has write copies, each on a different machine.

1. **Opening.** At the third synced change of no more than 64 KB within 2 seconds, the mount asks the active master for a journal. The master chooses the chunk servers, creates the journal on them, and records in its log which file, journal, chunk servers and mount belong together. A file has at most one journal. Files with setuid or setgid get none.
2. **Writing.** The mount numbers each change and sends it to all the journal's chunk servers at the same time: number, time, places in the file, content, checksum. **The program gets its answer once all of them have the change.** A chunk server accepts only the next number in order. Each change includes everything that was written before it, synced or not, so the journal always holds the beginning of what was written, without gaps.
3. **Saving.** The mount also keeps the written data in its memory, and saves it to the file in the background the usual way, as chunks. Because the data in the journal is already safe, this save waits for 15 seconds, or 48 MB, instead of the usual 2 seconds: each save writes whole pieces of the file again, so fewer saves wear the disks less. Data that no program has synced is still saved after 2 seconds. Each save also records up to which number the journal's changes are now in the file. The save and this number are one entry in the masters' log. The chunk servers then drop the changes that are no longer needed.
4. **Closing.** The mount gives the journal up after 5 seconds without a change, or when the file is truncated or its attributes are set.
5. **Taking it in.** When anyone else wants the file, or the mount is gone, the active master puts the journal's remaining changes into the file. The next section describes how.

Chunks are still never changed in place. Changes are only ever added to the end of a journal.

`sennit mount --no-journals` turns journals off for a mount. NFS and S3 don't use journals.

## One way to end a journal

The master never asks the mount to give a journal back. **Whoever wants the file, and whether the mount is alive or not, the active master always does the same:**

1. It records in its log that the journal is **sealed**. From then on, the mount's saves from this journal are refused, and the mount is told. The mount then forgets the data it had in the journal, because saving that data is no longer its job. Data that was not in the journal yet is saved by the mount like any other write.
2. It seals the journal on the chunk servers, which then refuse further changes.
3. It puts the changes that are not in the file yet into the file, in order.
4. It records that the file has no journal, and tells the chunk servers to delete the journal.

While the master does this, it waits for no mount. A mount may hold the file's folder, so that it can create and remove files there without asking the masters. Usually the master asks such a mount to give the folder back before others change anything in it. But that mount may be removing this very file at that moment, and be waiting for the master. So the master doesn't ask it here. This is safe because only the file's content changes, and the mount is told about that.

If the master dies partway through, the next active master does these steps again. Nobody else can change the file in the meantime. A late change from an older master is refused, because each change says which number it follows.

**The metadata itself refuses** every operation that would show or change a file that has a journal: reading, listing, writing, truncating, renaming, removing, and cloning a folder above it. The master then takes the journal in and tries the operation again, so nothing can bypass the journal. Only the mount that has the journal may read the file, and save changes from the journal. Taking a lock on the file doesn't end the journal: whoever gets the lock must ask the masters before reading or writing anyway.

After a journal is taken away, the mount waits 2 seconds before it asks for the next one for that file. This wait doubles each time, up to a minute.

## Why it is safe

**There is one order for all changes.** Only one mount writes to a journal, and it numbers the changes. Everything else that concerns the file goes through the active master.

**Acknowledged changes are on enough machines**: as many as the bucket's write copies.

| What happens | What SennitFS does | Acknowledged changes |
| --- | --- | --- |
| The mount dies | If anyone wants the file, the journal is taken in immediately. Otherwise it is taken in when the mount's session ends | All there: each is on every one of the chunk servers |
| The mount is only cut off from the masters | The same, once the mount's lease has ended, after about a second. The mount can continue to add changes for as long as the chunk servers accept them. They refuse once the journal is sealed, and everything they accepted before that is taken in too. The mount asks the masters before it uses the data it holds | All there. Changes that were not acknowledged may be there or not, as with any disk |
| A chunk server dies or hangs | The mount gives the journal up after a second and saves through the masters | All there |
| A chunk server's disk is full | The chunk server refuses the next change, and keeps the changes it has. The mount gives the journal up and saves through the masters. If there is no space for that either, the program gets an error | All there. If the mount dies at that point, the file can't be read until there is space to take the journal in |
| The mount and one chunk server die together | The master takes the journal in from another chunk server | All there |
| The mount and all chunk servers of the journal are down | The file can't be read until one of the chunk servers is back | There when one is back. Lost only if all those disks are lost |
| A chunk server's machine went down after the journal was opened, or part of its journal can't be read | The master doesn't trust this chunk server to have the whole journal. It also asks the others, and waits for them. The longest journal counts | All there, if one of the others has the whole journal |
| The active master changes | The journal is recorded in the log, so the new active master knows about it. Meanwhile the mount continues to write, straight to the chunk servers | All there |
| All machines lose power at the same moment | The same as for chunks and the masters' log: changes that were not on the disks yet are lost | The last moments can be lost |

**Locks:** when a session ends, its journals are sealed in the same log entry. So no mount can continue to write under a lock that it has lost.

**What a mount knows:** a mount can have a save refused because its journal is gone, before the usual notification about that reaches it. The refusal itself makes the mount ask for the file again. A journal can also be taken away while a change is being added to it. That change may then also be on its way as an ordinary save. The program then waits for that save, because it must not arrive after changes made by others.

**Late requests:** only the active master can create a journal. A chunk server refuses a change for a journal it doesn't know, so a change that arrives late can't bring a deleted journal back.

## The masters keep metadata only

- When one machine changes a file, the small changes go to its journal.
- When several machines change the same file, each small change is stored on chunk servers first, and then the masters are told. That is one round trip more than before.

## What it gains, and what is written to the disks

Measured on one machine with an AMD 4800U and one NVMe disk, all in one container: three simulated machines, each with a master and a chunk server, and a mount on a fourth. The round trip between them takes 0.38 ms. There are 2 copies, and each test ran once. "Before" is `2d39c27`, with chunks of 1 MiB. "ext4" is the same program on the same disk without SennitFS, so with one copy and no network.

| Each change synced | Unit | Better | Before | With journals | ext4, one copy |
| --- | --- | --- | --- | --- | --- |
| 4 KB at random places in 64 MB | a second | higher | 387 | **967** | 1,009 |
| SQLite in WAL mode | inserts a second | higher | 243 | **601** | 424 |
| SQLite with its own journal file | inserts a second | higher | 67 | 63 | **145** |
| MariaDB, 1 client | inserts a second | higher | 339 | **729** | 682 |
| MariaDB, 16 clients | inserts a second | higher | 2,617 | **5,495** | 3,573 |
| **Written to all disks together** | | | | | |
| 4 KB at random places in 64 MB | KB a change | lower | 54.0 | 34.5 | **4.0** |
| SQLite in WAL mode | KB an insert | lower | 27.4 | **11.2** | 24.3 |
| SQLite with its own journal file | KB an insert | lower | 89.6 | **52.1** | 80.9 |
| MariaDB, 1 client | KB an insert | lower | 10.4 | 2.9 | **2.6** |
| MariaDB, 16 clients | KB an insert | lower | 3.5 | **1.4** | 1.7 |

- ext4 flushes the disk for each change, one to six times. SennitFS flushes once a second, because other machines have the change too (see "Writing to disk" in [design.md](design.md)). It can therefore be faster than the disk alone, and flushes about 100 times less often.
- With chunks of 64 KiB all results are much the same, because this file is small. In a large file, far less is written with chunks of 64 KiB: see [databases](databases.md).
- SQLite with its own journal file creates and removes that file for each change. The masters handle this, so the journals described here don't help. WAL mode is ten times as fast.
- Data in a journal is saved to the file after 15 seconds, or 48 MB, or 5 seconds without changes. Saving after 2 seconds wrote 64.8 KB for each change of 4 KB, instead of 34.4.

## What it costs

- Another machine that opens the file waits until the journal is taken in: a few milliseconds, or about a second if the mount is gone. If a mount that is gone had *locked* the file, others can lock it only when that mount's session ends, after up to a minute. This was already so before journals.
- **Files that several machines write at the same time gain nothing.** They get no journal, and their changes still go through the masters.
- If one of the chunk servers is slow, every write is slow. The mount then gives the journal up.
- Journals are a second way to write, which can fail in its own ways. That is the real price.

Journals also work for buckets with three copies and for buckets with rules by tags.

## How it is tested

- `TestJournalModel` (package nfs): three machines change one file under a lock, and another machine reads it without a lock. Meanwhile machines are switched off, cut off and lose their sessions, chunk servers go down and lose their data, masters change, and answers get lost. Each time the file passes to another machine, every acknowledged change must be there, in order.
- `test/mutate-journal.sh` breaks each rule on purpose, one at a time, to check that a test notices.
- `test/journal.sh` kills the mount in the middle of writing, and then has SQLite and MariaDB check their data.
