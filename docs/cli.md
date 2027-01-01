# Command line

```bash
sennit status
```

It needs the masters, and a key for the role `admin` or the cluster key. Both are in the [configuration](configuration.md), which it finds as `sennit.toml` in the current folder or in `/etc/sennitfs`. Another is named with `--config FILE`, or for all commands with `export SENNIT_CONFIG=FILE`.

`--help` after any command says what it takes. The token of a user with `--control` will do as a key: `sennit status --masters node1=10.0.0.1:7700 --key-file anna.token`.

| Command | What it is for | Guide |
| --- | --- | --- |
| `sennit dev` | A whole cluster on this machine, to try it | [Getting started](getting-started.md) |
| `sennit run` | Run the roles that the configuration has | [Configuration](configuration.md) |
| `sennit mount` | Mount the storage, on Linux | [Mount](mount.md) |
| `sennit status` | Is all well. With `--check` in one line and an exit code | [Monitoring](monitoring.md) |
| `sennit alert test` | Send a test message to who is told of problems | [Monitoring](monitoring.md) |
| `sennit bucket` `create`, `set`, `list`, `delete`, `delete-versions`, `lifecycle`, `policy` | Buckets, their copies, archiving, quota, permissions, versions, locks, what is deleted when old, and S3 policies | [Buckets](buckets.md), [versions](versions.md), [lifecycle](lifecycle.md), [policies](policies.md) |
| `sennit snapshot` `create`, `list`, `delete`, `schedule` | Keep what a bucket had | [Snapshots](snapshots.md) |
| `sennit clone` | Copy a folder within the storage | [Copying](clone.md) |
| `sennit send` | Keep a folder of another cluster the same | [Sending](send.md) |
| `sennit promote` | Bring archived files back | [Tags and archiving](tags-and-archiving.md) |
| `sennit user` `create`, `list`, `access`, `password`, `secret`, `token`, `delete` | Who may use it | [Users](users.md) |
| `sennit key` `cluster`, `create`, `list`, `allow`, `revoke`, `rotate`, `renew` | Keys for its parts, and another cluster key | [Keys](keys.md) |
| `sennit server` `list`, `tag`, `untag`, `drain`, `undrain`, `balance`, `forget` | Chunk servers and disks | [Servers and disks](servers-and-disks.md) |
| `sennit master` `list`, `add`, `remove`, `backup`, `rescue` | Masters and their metadata | [Masters](masters.md), [backup](backup.md) |
| `sennit version` | Which version this is, without asking the cluster | |
| `sennit maintenance` `on`, `off` | Move no data while you work on servers and disks | [How to](change-disks-and-servers.md) |
| `sennit repair` `damaged`, `give-up-journal` | After machines were lost for good | [Servers and disks](servers-and-disks.md) |

`source <(sennit completion zsh)` (or `bash`, `fish`, `powershell`) completes commands and flags, once `sennit` is in your `PATH`.
