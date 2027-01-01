# Ansible

The role in [`ansible/roles/sennitfs`](../ansible/roles/sennitfs) installs SennitFS on Linux with systemd, and upgrades a running cluster to a new version, one machine after another. Copy it into your `roles` folder. On Debian and Ubuntu it installs the [package](debian.md), if the release has one. On other systems it installs the program from the zip.

| | Debian and Ubuntu | Others |
| --- | --- | --- |
| Program | `/usr/bin/sennit` | `/usr/local/bin/sennit` |
| Service | from the package | written by the role |
| Runs as | `sennit`, which becomes the owner of the folders in `disks` and `disk_cache` | root |
| Mounts as a service | [`sennitfs-mount@`](mount.md#linux) | your own |

A machine keeps whichever of the two it already has. The user in "Runs as" must be able to read other files that the configuration names, such as a certificate.

```yaml
# site.yml
- hosts: sennitfs
  become: true
  serial: 1                # one machine at a time
  any_errors_fatal: true   # and stop after one that failed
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
sennitfs_cluster_key: "{{ vault_sennitfs_cluster_key }}"   # created once: sennit key cluster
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

`sennitfs_config` is the whole [configuration](configuration.md), exactly as it is written to `/etc/sennitfs/sennit.toml`. Values that differ between machines come from the inventory. Then [create a user for yourself](getting-started.md#set-up-a-cluster) on one of them.

## Which version

By default the role installs **the latest release on GitHub** each time you run the playbook. To stay on one version:

```yaml
sennitfs_version: "0.9.0"
```

Or for one run: `ansible-playbook site.yml -e sennitfs_version=0.9.0`. The role checks the file against the checksum that GitHub has for it. Nothing is downloaded or restarted if that version is already installed and nothing else changed.

## An upgrade

On each machine the role waits until `sennit status --check` finds no problem, restarts SennitFS, and waits again until there is no problem. **If there is still a problem after 5 minutes, the playbook stops**, and the other machines stay unchanged. Warnings don't stop it.

- **The role refuses to go back to an older version, or to skip a version**: it upgrades 0.8 to 0.9, but not to 0.10. See [a new version](servers-and-disks.md#a-new-version).
- **Make a [backup](backup.md) first**, as you can't go back.
- **The role doesn't restart mounts.** Restart them when it suits you.
- **When you change the configuration,** the role follows the same steps.
- **To see what it would do** without changing anything: `ansible-playbook site.yml --check`.
- **If the cluster has a problem that only a restart or another setting solves**, use `-e sennitfs_wait=false`.

## Settings

| Setting | Default | |
| --- | --- | --- |
| `sennitfs_version` | `latest` | The version to install: `latest`, or a version like `"0.9.0"` |
| `sennitfs_config` | empty | The configuration. If empty, only the program is installed, for a machine with a mount |
| `sennitfs_cluster_key` | empty | Written to `/etc/sennitfs/key` if that file doesn't exist. An existing key is never overwritten, as [`sennit key rotate`](keys.md#another-cluster-key) changes it |
| `sennitfs_wait` | `true` | Wait until the cluster has no problems, before and after a restart |
| `sennitfs_wait_seconds` | `300` | How long to wait |
| `sennitfs_repo`, `sennitfs_api` | `paularlott/sennitfs`, `https://api.github.com` | Where to find releases |
| `sennitfs_token` | empty | A GitHub token, for a private repository |

**What was tested:** the role was tested on Ubuntu 26.04 in virtual machines, with three machines and with one: a new cluster, upgrades, versions it must refuse, a server that is down, a wrong setting, and a change that was interrupted. On 1 January 2027 the package was tested in the same way, on three machines: a new cluster, running the playbook again without a change, an upgrade from 0.9 to a trial build of 0.10 together with a changed setting, and refusals. Only Ubuntu was tested, also with the zip. The releases came from a server that answers like GitHub, as [none is published yet](next.md). `sennitfs_token` hasn't been tested.
