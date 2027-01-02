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

On macOS or Linux with [Homebrew](https://brew.sh):

```bash
brew install paularlott/tap/sennit
```

Or download it from the [latest release](https://github.com/paularlott/sennitfs/releases/latest): a zip with the program for Linux and macOS, or [a package](docs/debian.md) for Debian and Ubuntu, each for amd64 and arm64. You can also [build it yourself](docs/releasing.md).

Then run:

```bash
sennit dev
```

This starts a whole cluster on your machine, with a web UI at http://127.0.0.1:7780 (user `admin`, password `sennitfs`).

## Set up a server

Create `/etc/sennitfs/sennit.toml`, where all commands look for it. Use the machine's own address, and a folder on the disk you want to use:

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

Create the cluster key and start the server, as root:

```bash
sennit key cluster > /etc/sennitfs/key && chmod 600 /etc/sennitfs/key
```

```bash
sennit run
```

Then, in another terminal, create a bucket and mount it:

```bash
sennit bucket create photos
mkdir -p /mnt/photos
sennit mount --path photos /mnt/photos
```

**For three machines**, use the same key and the same file on each, but with its own `name` and addresses, and list all three in `masters`. Every file is then stored on two machines, and any one of the three can fail. [Getting started](docs/getting-started.md) covers this, as well as S3, the web UI and starting SennitFS with systemd. There is also [a package](docs/debian.md) for Debian and Ubuntu.

## How it works

- **Masters** (1, 3 or 5) store the metadata: buckets, folders, file names, users and where each chunk is.
- **Chunk servers** store the content of files, in chunks of 1 MiB, on any number of disks. Identical chunks are only stored once.
- **S3 and NFS servers**, as many as you need, and **mounts** move data directly to and from the chunk servers.

## Docs

| Using SennitFS | Running SennitFS | Background |
| --- | --- | --- |
| [Getting started](docs/getting-started.md) | [Configuration](docs/configuration.md) | [Design](docs/design.md) |
| [Buckets](docs/buckets.md) | [Production checklist](docs/production.md) | [Journals for databases](docs/journals.md) |
| [S3](docs/s3.md) | [Servers and disks](docs/servers-and-disks.md) | [Benchmarks](docs/benchmarks.md) |
| [Mount](docs/mount.md) | [Masters](docs/masters.md) | [Testing](docs/testing.md) |
| [NFS](docs/nfs.md) | [Keys](docs/keys.md) | [Possible next steps](docs/next.md) |
| [Users](docs/users.md) | [Backup](docs/backup.md), [encrypting the disks](docs/disk-encryption.md) | |
| [Snapshots](docs/snapshots.md) | [Where data is placed](docs/placement.md), [tags and archiving](docs/tags-and-archiving.md) | |
| [File versions and object lock](docs/versions.md) | [Web UI](docs/web-ui.md), [API](docs/api.md) | |
| [Cloning folders](docs/clone.md) | [Monitoring and alerts](docs/monitoring.md) | |
| [Sending to another cluster, and getting data back](docs/send.md) | [Deleting old files automatically](docs/lifecycle.md) | |
| [Immutable snapshots](docs/immutable-snapshots.md) | [Adding, removing and replacing disks and servers](docs/change-disks-and-servers.md) | |
| [Databases and virtual machines](docs/databases.md) | [Bucket policies](docs/policies.md) | |
| [Command line](docs/cli.md) | [Docker](docs/docker.md) | |
| [Ansible](docs/ansible.md) | [Building and releasing](docs/releasing.md) | |

**The name:** *sennit* is a sailors' word for cord braided by hand from several strands. No single strand is the rope, and the rope holds when one breaks. Here, the strands are your machines.

## Support SennitFS

SennitFS is free and open source. If it is useful to you, you can [sponsor its development](https://github.com/sponsors/paularlott). Bug reports and test results from real hardware help too.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) and the [code of conduct](CODE_OF_CONDUCT.md).

## Licence

[Apache 2.0](LICENSE.txt). Third-party code is listed in [NOTICE.md](NOTICE.md).
