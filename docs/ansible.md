# With Ansible

The role in [`ansible/roles/sennitfs`](../ansible/roles/sennitfs) installs SennitFS on Linux with systemd, and brings a running cluster to a new version, one machine after another. Copy it into your `roles` folder. On Debian and Ubuntu it installs the [package](debian.md), if the release has one, and elsewhere the program from the zip.

| | Debian and Ubuntu | Others |
| --- | --- | --- |
| Program | `/usr/bin/sennit` | `/usr/local/bin/sennit` |
| Service | of the package | written by the role |
| Runs as | `sennit`, which gets the folders in `disks` and `disk_cache` | root |
| Mounts as a service | [`sennitfs-mount@`](mount.md#linux) | your own |

A machine stays with the one of the two that it has. Other files that the configuration names, such as a certificate, have to be readable for that user.

```yaml
# site.yml
- hosts: sennitfs
  become: true
  serial: 1                # one machine at a time
  any_errors_fatal: true   # and none after one that failed
  roles:
    - sennitfs
```

```ini
# inventory
[sennitfs]
node1 address=10.0.0.1
node2 address=10.0.0.2
node3 address=10.0.0.3
```

```yaml
# group_vars/sennitfs.yml
sennitfs_cluster_key: "{{ vault_sennitfs_cluster_key }}"   # made once: sennit key cluster
sennitfs_config: |
  name = "{{ inventory_hostname }}"
  cluster_key_file = "/etc/sennitfs/key"
  masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
  data = "/var/lib/sennitfs"
  listen = "{{ address }}:7700"

  [master]

  [chunks]
  disks = ["/mnt/ssd1"]
```

`sennitfs_config` is the whole [configuration](configuration.md), as it is written to `/etc/sennitfs/sennit.toml`. What differs between machines comes from the inventory. Then [make yourself a user](getting-started.md#a-cluster-of-your-own) on one of them.

## Which version

By default it is **the latest release on GitHub**, each time the playbook is run. To stay at one:

```yaml
sennitfs_version: "0.9.0"
```

or once: `ansible-playbook site.yml -e sennitfs_version=0.9.0`. The checksum that GitHub has for the file is compared. Nothing is downloaded or restarted if that version is there and nothing else changed.

## An upgrade

On each machine the role waits until `sennit status --check` finds no problem, restarts SennitFS, and waits for that again. **If it doesn't get well in 5 minutes the playbook stops**, and the other machines stay as they are. Warnings don't stop it.

- **It refuses to go back, or to leave out a version**: 0.8 to 0.9, but not to 0.10. See [a new version](servers-and-disks.md#a-new-version).
- **Make a [backup](backup.md) first**, as there is no way back.
- **Mounts** aren't restarted by it. Do that when it suits.
- **With a change of the configuration** it does the same.
- **To see first what it would do:** `ansible-playbook site.yml --check`.
- **If the cluster has a problem that only a restart or another setting solves**, give `-e sennitfs_wait=false`.

## Settings

| Setting | Default | |
| --- | --- | --- |
| `sennitfs_version` | `latest` | Or a version, like `"0.9.0"` |
| `sennitfs_config` | empty | The configuration. Empty installs only the program, for a machine with a mount |
| `sennitfs_cluster_key` | empty | Written to `/etc/sennitfs/key` if that isn't there. Never over one that is, as [`sennit key rotate`](keys.md#another-cluster-key) changes it |
| `sennitfs_wait` | `true` | Wait for a cluster without problems before and after a restart |
| `sennitfs_wait_seconds` | `300` | How long |
| `sennitfs_repo`, `sennitfs_api` | `paularlott/sennitfs`, `https://api.github.com` | Where releases are |
| `sennitfs_token` | empty | A GitHub token, for a private repository |

**Tried** on Ubuntu 26.04 in virtual machines, with three machines and with one: a new cluster, upgrades, versions it has to refuse, a server that is down, a wrong setting, and a change that was interrupted. On 1 January 2027 the package was tried in the same way, on three machines: a new cluster, running it again without a change, 0.9 to a trial build of 0.10 together with a changed setting, and refusals. Only Ubuntu was tried, with the zip too. The releases came from a server that answers as GitHub does, as [none is published yet](next.md). `sennitfs_token` hasn't been tried.
