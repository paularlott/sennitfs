# Command line

```bash
sennit status
```

Commands need the addresses of the masters, and either a key for the role `admin` or the cluster key. Both are in the [configuration](configuration.md). `sennit` looks for `sennit.toml` in the current folder and in `/etc/sennitfs`. To use another file, add `--config FILE`, or set it for all commands with `export SENNIT_CONFIG=FILE`.

Add `--help` to any command to see its arguments and flags. You can also use the token of a user with `--control` as the key: `sennit status --masters node1=10.0.0.1:7700 --key-file anna.token`.

| Command | What it is for | Guide |
| --- | --- | --- |
| `sennit dev` | Start a whole cluster on this machine, to try SennitFS | [Getting started](getting-started.md) |
| `sennit run` | Run the server roles in the configuration | [Configuration](configuration.md) |
| `sennit mount` | Mount the storage, on Linux | [Mount](mount.md) |
| `sennit status` | Show the state of the cluster. With `--check`, show its health in one line and set the exit code | [Monitoring](monitoring.md) |
| `sennit alert test` | Send a test alert to everyone who is set up to receive alerts | [Monitoring](monitoring.md) |
| `sennit bucket` `create`, `set`, `list`, `delete`, `delete-versions`, `lifecycle`, `policy` | Manage buckets: copies, archiving, quota, permissions, versions, locks, automatic deletion of old files, and S3 policies | [Buckets](buckets.md), [versions](versions.md), [lifecycle](lifecycle.md), [policies](policies.md) |
| `sennit snapshot` `create`, `list`, `delete`, `schedule` | Keep the contents of a bucket as they are at one moment | [Snapshots](snapshots.md) |
| `sennit clone` | Copy a folder within the storage | [Copying](clone.md) |
| `sennit send` | Keep a folder on another cluster the same as one here | [Sending](send.md) |
| `sennit receive` | Get a folder from another cluster, such as a backup | [Getting data back](send.md#getting-your-data-back) |
| `sennit remove` | Delete a folder and everything in it at once | [Large folders](buckets.md#deleting-a-large-folder) |
| `sennit promote` | Move archived files back | [Tags and archiving](tags-and-archiving.md) |
| `sennit user` `create`, `list`, `access`, `password`, `secret`, `token`, `api-token`, `delete` | Manage users and their access | [Users](users.md) |
| `sennit key` `cluster`, `create`, `list`, `allow`, `revoke`, `rotate`, `renew` | Manage keys for the parts of the cluster, and change the cluster key | [Keys](keys.md) |
| `sennit server` `list`, `tag`, `untag`, `drain`, `undrain`, `balance`, `forget` | Manage chunk servers and their disks | [Servers and disks](servers-and-disks.md) |
| `sennit master` `list`, `add`, `remove`, `promote`, `backup`, `rescue` | Manage the masters, and back up their metadata | [Masters](masters.md), [backup](backup.md) |
| `sennit version` | Show the version of this program, without contacting the cluster | |
| `sennit maintenance` `on`, `off` | Pause rebalancing and repair while you work on servers and disks | [How to](change-disks-and-servers.md) |
| `sennit repair` `damaged`, `give-up-journal` | Find and recover files after machines were permanently lost | [Servers and disks](servers-and-disks.md) |

To complete commands and flags with the Tab key, run `source <(sennit completion zsh)` (or `bash`, `fish`, `powershell`). `sennit` must be in your `PATH`.
