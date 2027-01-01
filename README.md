<div align="center">

<img src="internal/ui/assets/logo.svg" alt="" width="96">

# SennitFS

**A distributed filesystem for a local network, built for performance and resilience.**

</div>

SennitFS is a distributed filesystem for local networks, providing shared storage over **S3**, **NFS** and a **native Linux mount**. Combine the available disk space across multiple machines into a single storage cluster. A single Go binary with no external service dependencies.

- **High availability.** If the active master fails, another takes over in about five seconds. Lost replicas are automatically rebuilt to restore the configured replication level.
- **Replicated writes.** With the default replication settings and three masters, acknowledged writes survive the loss of any single machine. Writes are acknowledged once the data is replicated and a majority of masters have recorded the change.
- **Multiple access protocols.** Access the same files through S3, NFS and the Linux mount, with support for Unix ownership, permissions and file locking. Tested with SQLite and MariaDB.
- **Snapshots and instant copies.** Schedule read-only snapshots with automatic expiry, copy entire directories in under a second by sharing existing data, and replicate changes incrementally to another cluster.
- **Storage tiering.** Combine SSDs and hard drives in the same cluster. Control where each bucket stores its data and automatically move inactive data to lower-cost storage.
- **Online expansion.** Start with a single machine and add disks, chunk servers and masters as your storage needs grow. The cluster automatically rebalances its data without downtime.
- **Simple management.** A web interface for everyday administration and a comprehensive command-line interface for management and automation.

> **SennitFS is alpha software.** It has been [extensively tested](docs/testing.md) in containers and on real hardware, including server failures, network interruptions and rolling upgrades. Long-term operation and recovery from real power failures still need further testing. Keep an independent backup of important data.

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
