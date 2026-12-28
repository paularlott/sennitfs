# What was tested

All on one Mac (18 cores), in December 2026, with Linux in containers (OrbStack). **Not tested: real servers, the SATA SSDs it is meant for, a real power cut, days of use, terabytes, or millions of files.**

## The failure test

`test/fault/run.sh`. Each run is a cluster of real processes in one container, each with its own network address. While 12 clients write all the time, one process after another is killed, paused, cut off (both ways, or only one way), or brought back with old or no data.

**What is checked:** every acknowledged write is noted, and its content compared later through another client, during the run and all of them again at the end. Clients also race to create the same name, and only one may win. At the end all masters must have the same state, and with chunk servers each chunk in use must be stored exactly twice, with nothing left over.

| | |
| --- | --- |
| Runs of 40 or 60 s of faults | 75: 74 passed |
| **Acknowledged writes lost or wrong** | **0 of 1,059,985** |
| Reads checked by content during the runs | 1,333,192 |
| Races for one name, each won by exactly one | 142,793 |
| **Times the active master was cut off** | **168** (24 were asked for) |
| Longest time without writes after that | usually 4 to 5 s, at most 9.6 s |

These are all runs since the test itself was finished. The code was still changing during them. **On the final code: 12 runs of 12 passed, with 50 cuts of the active master.** Five runs had 5 masters and five kept chunks as files.

Faults, over all runs:

| Masters | | Chunk servers | |
| --- | --- | --- | --- |
| Active cut off | 168 | Killed | 17 |
| Active killed / paused | 21 / 17 | All killed at once | 3 |
| Active back with old data / none | 7 / 9 | Paused / cut off | 16 / 18 |
| Another killed / paused / cut off | 11 / 14 / 18 | Cut off with the active master | 16 |
| Another back with old data / none | 12 / 8 | Back with old data / none | 7 / 3 |
| All killed at once | 9 | One disk lost | 27 |
| One link between two cut | 16 | Chunks damaged on disk | 24 |

**The run that failed** (seed 4010) lost nothing. The test waits for the cluster to say twice in a row that no chunk lacks a copy, and it didn't within 90 s. The scan listed the disks before it read some of the records, so chunks just written looked missing for a moment. The scan was put right, not the test, and the same seed passes.

The first two runs ever failed before any fault, through mistakes in the test (it expected S3 names to find folders, and links to have modes). They aren't counted.

### What it doesn't cover

- Two failures at once, beyond "all killed" and "active cut off while another is paused".
- Clocks that are wrong.
- Killing leaves what was written with the operating system. **Losing power doesn't, and that was only simulated**, by damaging the chunk store's files in its unit tests.

## The log in simulation

`go test ./internal/mlog`. The masters' log runs on virtual time with a network that loses, delays and repeats messages, and disks that go back in time. Masters are told to take over at random, several at once, so the leader's advice is as bad as can be.

- 800 runs on the final code: 712,252 changes acknowledged, 19,146 takeovers, none lost. Before a last change to how it stops, 3,200 other runs: 2,855,020 acknowledged, none lost.
- `test/mutate-mlog.sh` breaks nine safety rules one at a time, and a test notices each.

## S3 and NFS

- **`test/nfs.sh`**, NFSv3 and v4.0, passed. A whole cluster, both NFS servers mounted by Linux: files written over one protocol read over the other, uid, gid and mode kept, renames, a few bytes changed inside a file. Then writing through both servers while the active master is paused for 15 s and a chunk server for 10 s: no write failed, and all of them (1,287 and 1,630 files in the last runs) were right through the other server and over S3.
- **`test/s3.sh`** with rclone, passed: 150 MiB multipart upload, ranges, server-side copy, move, sync with deletions, all content compared through the other server.
- **`internal/nfs/linuxtest/run.sh`**: 199 checks passed, against the cluster in memory. Create, rename, partial writes, chown, chmod, locks between servers, `git`, `fio`, and what ordinary users may not do.

Not tried: the AWS command line and SDKs, macOS and Windows as NFS clients, Kerberos.

## The rest

`go vet` is clean, and all unit tests pass with the race detector. The web UI was tried in one browser against a running cluster: sign-in, overview, buckets and users were looked at. Its changes were tested against the cluster in memory, not by hand on a running one.
