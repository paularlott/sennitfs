# Design: small overwrites straight to the chunk servers

Not built yet. This is for deciding whether to.

## Why

A program that writes 4 KB and waits until it is safe waits for two trips over the network: from the mount to the active master and back, and from there to another master and back. With servers 0.42 ms apart that was 0.84 of 1.04 ms (one Intel server, three masters in one container with that delay, one job). The masters' own work after a majority has the change takes 0.02 ms, so making them faster gains nothing more here.

Sent straight to the chunk servers, all at the same time, it is **one trip**. The estimate is 0.6 to 0.7 ms instead of 1.04. It hasn't been measured.

## How

A mount that keeps changing a file in small steps gets a **journal** for it: a short list of changes on as many chunk servers as the bucket has write copies, each on another machine.

1. **Opening.** After a few small synced changes of a file within 2 seconds the mount asks the active master for a journal. That is an entry in the masters' log: this file, this journal, these chunk servers, this mount. A file has one at most.
2. **Writing.** The mount numbers each change and sends it to all the journal's chunk servers at once: number, place in the file, content, checksum. Each adds it to the end and answers. **The program gets its answer once all of them have it.** A chunk server takes the next number only.
3. **Taking it in.** Every few MB, or when the file is quiet for some seconds, the mount stores what changed the usual way, as chunks, with one ordinary change in the masters' log. That says up to which number the journal is in the file now, and the chunk servers drop that part.
4. **Closing.** When the file is closed, when it is quiet, or when anybody else wants it.

Chunks are still never changed in place. The journal is only added to.

## Why it is safe

**One order for every change.** Only one mount writes a journal, and it numbers the changes. Anything else about the file goes through the active master: another machine reading, writing, renaming, deleting, cloning, cutting it, S3, NFS, a lock. Before the master answers it has the mount take the journal in, as it does today with folders that a mount holds. So two machines never write past each other, and nobody reads old content.

**What was acknowledged is on enough machines**: as many as the bucket's write copies, as now.

| What happens | What is done | Acknowledged changes |
| --- | --- | --- |
| The mount dies | Its lease ends after a second. The active master **seals** the journal on the chunk servers, which then refuse more, and takes in the longest one it finds | All there: each is on every one of them |
| The mount is only cut off | The same. When it comes back, its next change is refused by the sealed ones, and as it needs all of them, one that is sealed is enough | All there. Changes that were not acknowledged may be there or not, as with any disk |
| A chunk server dies or hangs | The mount still has in memory all that isn't taken in. It saves that through the masters, and asks for another journal elsewhere | All there. The write under way waits, for about a second |
| Mount and one chunk server die together | The master seals and reads the other one | All there |
| Mount and all chunk servers of the journal are away | The file can't be read until one is back, and `sennit status` has to say so | There when one is back. Gone only if all those disks are |
| The active master changes | The journal is in the log, so the new one knows of it. The mount writes on meanwhile | All there |
| Power fails everywhere at once | As for chunks and the masters' log today: what wasn't on the disks yet is lost | The last moments can be lost, as now |
| Taking it in is asked for twice | The file's record has the number it is at, so nothing is taken in twice or on top of something later | All there |

**Locks:** when a session ends, its journals are sealed and taken in before another gets a lock on the file. So nobody writes on under a lock that is lost.

## The masters keep metadata only

Today the masters hold the content of small synced changes for some seconds, as that saves a trip over the network ("carried", `carry_mb`, `no_carry`). With journals nothing needs that any more. **Once journals are complete, all of it goes: the content in the masters' log and state, its code, and both settings.**

- One machine changing a file: its journal.
- Several machines changing the same file: each small change is stored on chunk servers first, and then the masters are told. That is one trip more than today.

It goes only after journals have passed their crash tests. Without either, each small synced write would be slower than now.

## What it costs

- Another machine that opens the file waits until the journal is taken in: some milliseconds, or about a second if the mount is gone.
- **Files that several machines write at the same time gain nothing.** They get no journal, and go through the masters as now.
- If one of the chunk servers is slow, each write is. The mount gives up the journal then.
- It is a second way to write, with its own ways to fail. That is the real price.

It also works for buckets with three copies and with rules by tags, where small changes can't go in the masters' log today.

## Before it counts as done

- A first version of only step 2, to measure whether the gain is real. **If it is under a quarter, stop.**
- A model test: random changes, readers and locks from several machines, with mounts, chunk servers and masters dying, cut off and coming back late, and answers lost. After each run every acknowledged change has to be there, in order.
- Each rule above broken on purpose, one at a time, to see that a test notices.
- SQLite's and MariaDB's own checks after the mount was killed in the middle of writing.
- The same measurements as in [benchmarks.md](benchmarks.md), on the servers.
