# Design: small overwrites straight to the chunk servers

## Why

A program that writes 4 KB and waits until it is safe waited for two trips over the network: from the mount to the active master and back, and from there to another master and back. Sent straight to the chunk servers, all at the same time, it is **one trip**. What that gains is in [benchmarks.md](benchmarks.md).

## How

A mount that keeps changing a file in small steps gets a **journal** for it: a list of changes on as many chunk servers as the bucket has write copies, each on another machine.

1. **Opening.** At the third synced change of no more than 64 KB within 2 seconds the mount asks the active master for a journal. The master chooses the chunk servers, makes the journal there, and notes in its log: this file, this journal, these chunk servers, this mount. A file has one at most. Files with setuid or setgid get none.
2. **Writing.** The mount numbers each change and sends it to all the journal's chunk servers at once: number, time, places in the file, content, checksum. **The program gets its answer once all of them have it.** A chunk server takes the next number only. Each change has all that was written before it, synced or not, so what is in the journal is always the beginning of what was written.
3. **Saving.** What was written stays in the mount's memory as well, and is saved in the background the usual way, as chunks. As it is safe already, that waits for 15 seconds, or 48 MB, not the usual 2 seconds: each save writes whole pieces of the file anew, so fewer of them wear the disks less. What nobody asked to be made safe is still saved after 2 seconds. That save also says up to which number the journal is in the file now: both are one entry of the masters' log. The chunk servers then drop what isn't needed.
4. **Closing.** After 5 seconds without a change, or when the file is cut or its attributes are set.
5. **Taking it in.** When anybody else wants the file, or the mount is gone.

Chunks are still never changed in place. The journal is only added to.

`sennit mount --no-journals` does without. NFS and S3 have none.

## One way to end it

There is no asking the mount to give a journal back. **Whoever wants the file, and whether the mount is alive or not, the active master does the same:**

1. It notes in its log that the journal is **sealed**. From then on the mount's saves by it are refused, and the mount is told before anybody else gets an answer. It then forgets what it had in the journal, as that isn't its to save any more. What wasn't in it yet it saves as any other write.
2. It seals the journal on the chunk servers, which then refuse more.
3. It puts what isn't in the file yet there, in order.
4. It notes that the file has no journal, and has the chunk servers delete it.

While it does that it waits for no mount. One may hold the folder of the file, to make and remove files there by itself, and is usually asked to give that back before others change anything there. But it may just be removing this very file, and waiting for the master. It isn't asked here, as only what is in the file changes, which it hears of.

If the master dies in between, the next one does it again. Nobody else can change the file meanwhile, and an older master's late change is refused, as each says which number it follows.

**The state itself refuses** all that would show or change a file that has a journal: reading, listing, writing, cutting, renaming, removing, cloning a folder above it. The master then takes the journal in and tries again. So nothing can go around it. Only the mount that has it may read the file, and save by it. A lock takes no journal away: who gets one has to ask before reading or writing.

A mount whose journal was taken away waits 2 seconds before it asks for the next one, and twice as long each time, up to a minute.

## Why it is safe

**One order for every change.** Only one mount writes a journal, and it numbers the changes. All else about the file goes through the active master.

**What was acknowledged is on enough machines**: as many as the bucket's write copies.

| What happens | What is done | Acknowledged changes |
| --- | --- | --- |
| The mount dies | Who wants the file has the journal taken in at once. Else that is done when its session ends | All there: each is on every one of the chunk servers |
| The mount is only cut off from the masters | The same, once its lease is over: after about a second. It can go on adding for as long as the chunk servers take it. Those refuse once the journal is taken in, and all that they took before is. It asks the masters before it uses what it has | All there. Changes that were not acknowledged may be there or not, as with any disk |
| A chunk server dies or hangs | The mount gives the journal up after a second and saves through the masters | All there |
| A chunk server's disk is full | It refuses the next change, and keeps those it has. The mount gives the journal up and saves through the masters. If that finds no room either, the program is told so | All there. If the mount dies then, the file can't be read until there is room to take the journal in |
| Mount and one chunk server die together | The master takes in the other one's | All there |
| Mount and all chunk servers of the journal are away | The file can't be read until one is back | There when one is back. Gone only if all those disks are |
| A chunk server's machine went down since, or some of its journal can't be read | It isn't trusted to have all of it: the others are asked too, and waited for. The longest one counts | All there, if one of the others is |
| The active master changes | The journal is in the log, so the new one knows of it. The mount writes on meanwhile, straight to the chunk servers | All there |
| Power fails everywhere at once | As for chunks and the masters' log: what wasn't on the disks yet is lost | The last moments can be lost |

**Locks:** when a session ends, its journals are sealed in the same entry of the log. So nobody writes on under a lock that is lost.

**What a mount knows:** its save can be refused as the journal is gone before it hears of that as all others do. The refusal itself has it ask for the file again. And if a journal goes while a change is added to it, that change may be on its way as an ordinary save too. The program then waits for that save, as it mustn't come after others' changes.

**Late requests:** only the active master can make a journal. A change for one that a chunk server doesn't know is refused, so one that comes late can't bring it back.

## The masters keep metadata only

Before there were journals the masters held the content of small synced changes for some seconds, as that saved a trip over the network. All of that is gone, with the settings `carry_mb` and `no_carry`.

- One machine changing a file: its journal.
- Several machines changing the same file: each small change is stored on chunk servers first, and then the masters are told. That is one trip more than before.

## What it gains, and what goes to the disks

One machine with an AMD 4800U and one NVMe disk, all in one container: three machines with master and chunk server and a mount on a fourth, with 0.38 ms there and back between them, 2 copies, one run each. "Before" is `2d39c27`, with chunks of 1 MiB. "ext4" is the same program on the same disk without SennitFS, so one copy and no network.

| Each change synced | Unit | Better | Before | With journals | ext4, one copy |
| --- | --- | --- | --- | --- | --- |
| 4 KB here and there in 64 MB | a second | higher | 387 | **967** | 1,009 |
| SQLite in WAL mode | inserts a second | higher | 243 | **601** | 424 |
| SQLite with a journal of its own | inserts a second | higher | 67 | 63 | **145** |
| MariaDB, 1 client | inserts a second | higher | 339 | **729** | 682 |
| MariaDB, 16 clients | inserts a second | higher | 2,617 | **5,495** | 3,573 |
| **Written to all disks together** | | | | | |
| 4 KB here and there in 64 MB | KB a change | lower | 54.0 | 34.5 | **4.0** |
| SQLite in WAL mode | KB an insert | lower | 27.4 | **11.2** | 24.3 |
| SQLite with a journal of its own | KB an insert | lower | 89.6 | **52.1** | 80.9 |
| MariaDB, 1 client | KB an insert | lower | 10.4 | 2.9 | **2.6** |
| MariaDB, 16 clients | KB an insert | lower | 3.5 | **1.4** | 1.7 |

- ext4 flushes the disk for each change, one to six times. SennitFS does once a second, as other machines have the change too (see "Writing to disk" in [design.md](design.md)). So it can be faster than the disk alone, and flushes some 100 times less often.
- With chunks of 64 KiB all of it is much the same, as this file is small. In a large one far less is written with those: see [databases](databases.md).
- SQLite with a journal of its own makes a file and removes it for each change. That is up to the masters, so journals here don't help it. WAL mode is ten times as fast.
- What is in a journal is saved after 15 seconds, or 48 MB, or 5 seconds without changes. Saving after 2 seconds wrote 64.8 KB for each change of 4 KB, not 34.4.

## What it costs

- Another machine that opens the file waits until the journal is taken in: some milliseconds, or about a second if the mount is gone. A file that was *locked* by a mount that is gone can only be locked by others when its session ends, after up to a minute. That was so before.
- **Files that several machines write at the same time gain nothing.** They get no journal, and go through the masters as now.
- If one of the chunk servers is slow, each write is. The mount gives up the journal then.
- It is a second way to write, with its own ways to fail. That is the real price.

It also works for buckets with three copies and with rules by tags.

## How it is tested

- `TestJournalModel` (package nfs): three machines change one file under a lock and another reads it without, while machines are switched off, cut off and lose their sessions, chunk servers go down and lose what they had, masters change, and answers get lost. After each change of hands every acknowledged change has to be there, in order.
- `test/mutate-journal.sh` breaks each rule on purpose, one at a time, to see that a test notices.
- `test/journal.sh` kills the mount in the middle of writing, and has SQLite and MariaDB check what is left.
