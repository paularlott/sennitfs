<div align="center">

<img src="internal/ui/assets/logo.svg" alt="" width="96">

# SennitFS

**A distributed filesystem for a local network, built for performance and resilience.**

</div>

LAN shared storage over **S3**, **NFS** and a **mount for Linux**, on several machines that each have a disk or more to spare. One Go binary, nothing else to run.

- **It goes on when a machine doesn't.** Everything is on as many machines as you say. If the active master goes, another takes over in about 5 seconds. Missing copies are made anew by themselves.
- **What was acknowledged survives the loss of any one machine.** A write counts once its content is on two machines (or as many as you choose) and a majority of the masters knows of it.
- **One set of files** through S3, NFS and the mount, with uid, gid, mode and locks. SQLite and MariaDB run on it.
- **Snapshots** by a schedule, read-only, that are there at once and age out. **Copies of whole folders** in well under a second whatever their size, as the copy shares the content. **Sending** to another cluster, only what changed.
- **Fast and slow disks:** say which buckets go where, and have what isn't written any more move to larger disks.
- **Grows from one machine.** Add disks, chunk servers and masters while it is used, and the cluster rebalances its storage.
- **A web UI** for the day to day, **and a command line** for all of it.

> **This is a proof of concept.** It is well tested for one ([how](docs/testing.md)), and runs on a few real servers, but hasn't been through months of use or a real power cut. Don't keep the only copy of anything on it.

## Try it

With Go 1.27.5 or later:

```bash
go build -o bin/sennit ./cmd/sennit
```

```bash
bin/sennit dev
```

That is a whole cluster on this machine, with a web UI at http://127.0.0.1:7780 (user `admin`, password `sennitfs`).

## A server of your own

One file, `/etc/sennitfs/sennit.toml`, which all commands find there, with the machine's own address and a folder on the disk to use:

```toml
name = "node1"
cluster_key_file = "/etc/sennitfs/key"
masters = ["node1=10.0.0.1:7700"]
data = "/var/lib/sennitfs"
listen = "10.0.0.1:7700"

[master]

[chunks]
disks = ["/mnt/ssd1"]
```

Make the key and start it, as root:

```bash
sennit key cluster > /etc/sennitfs/key && chmod 600 /etc/sennitfs/key
```

```bash
sennit run
```

Then, in another terminal, make a bucket and use it:

```bash
sennit bucket create photos
mkdir -p /mnt/photos
sennit mount --path photos /mnt/photos
```

**For three machines** it is the same file on each, with its own `name` and addresses, all three in `masters`, and the same key. Then every file is on two of them, and any one can fail. [Getting started](docs/getting-started.md) has that, S3, the web UI and starting it with systemd. For Debian and Ubuntu there is [a package](docs/debian.md).

## How it is built

- **Masters** (1, 3 or 5) keep buckets, folders, files, users and where chunks are.
- **Chunk servers** store what is in files, in chunks of 1 MiB, on any number of disks. Equal chunks are stored once.
- **S3 and NFS servers**, as many as you like, and **mounts** move data directly to and from the chunk servers.

## Docs

| To use it | To run it | How and why |
| --- | --- | --- |
| [Getting started](docs/getting-started.md) | [Configuration](docs/configuration.md) | [Design](docs/design.md) |
| [Buckets](docs/buckets.md) | [For production](docs/production.md) | [Journals for databases](docs/journals.md) |
| [S3](docs/s3.md) | [Servers and disks](docs/servers-and-disks.md) | [Benchmarks](docs/benchmarks.md) |
| [Mount](docs/mount.md) | [Masters](docs/masters.md) | [What was tested](docs/testing.md) |
| [NFS](docs/nfs.md) | [Keys](docs/keys.md) | [What could be next](docs/next.md) |
| [Users](docs/users.md) | [Backup](docs/backup.md) | |
| [Snapshots](docs/snapshots.md) | [Tags and archiving](docs/tags-and-archiving.md) | |
| [Old versions and locked objects](docs/versions.md) | [Web UI](docs/web-ui.md) | |
| [Copying within the storage](docs/clone.md) | [Monitoring and alerts](docs/monitoring.md) | |
| [Sending to another cluster](docs/send.md) | [Deleting what is old](docs/lifecycle.md) | |
| [Snapshots that can't be changed or deleted](docs/immutable-snapshots.md) | [How to add, remove and replace disks and servers](docs/change-disks-and-servers.md) | |
| [Databases and virtual machines](docs/databases.md) | [Bucket policies](docs/policies.md) | |
| [Command line](docs/cli.md) | [In a container](docs/docker.md) | |
| [With Ansible](docs/ansible.md) | [Building and releasing](docs/releasing.md) | |

**The name:** *sennit* is a sailors' word for cord braided by hand from several strands. None of them is the rope, and it holds when one parts. Here the strands are your machines.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) and the [code of conduct](CODE_OF_CONDUCT.md).

## Licence

[Apache 2.0](LICENSE.txt). What comes from others is listed in [NOTICE.md](NOTICE.md).
