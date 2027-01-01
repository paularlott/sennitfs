# On Debian and Ubuntu

One package has the servers, the mount and all commands, with services for systemd. It isn't published yet: [`task deb`](releasing.md) builds it for amd64 and arm64.

```bash
apt install ./sennitfs_0.9.0-1_amd64.deb
```

## A server

Nothing runs until there is a configuration. On each machine, as root:

1. **The settings:** change names, addresses and disks in the file. For three machines it has the line to use in place of `masters`.

   ```bash
   cp /usr/share/doc/sennitfs/examples/sennit.toml /etc/sennitfs/sennit.toml
   ```

2. **The cluster key:** made once on the first machine, and copied to the others. Keep a copy somewhere safe.

   ```bash
   sennit key cluster > /etc/sennitfs/key && chmod 600 /etc/sennitfs/key
   ```

3. **The disks** belong to the user `sennit`, which the service runs as. Do this before the start, for each folder in `disks`:

   ```bash
   chown -R sennit: /mnt/ssd1
   ```

4. **Start it.** From then on it starts with the machine.

   ```bash
   systemctl restart sennitfs
   ```

Then [make yourself a user](getting-started.md#a-cluster-of-your-own). Commands find the configuration by themselves, as root or with `sudo`, since it is closed to others: `sudo sennit status`. `journalctl -u sennitfs` has what the service says. If `sennit status` shows `permission denied` for a disk, do step 3 and restart.

A mount that starts with the machine is a service too: see [mount](mount.md#linux).

## An upgrade

Installing a new version **doesn't restart anything**, as all machines may get it at the same moment. What runs goes on with the old one. Then, on one machine after another:

```bash
systemctl restart sennitfs
```

Go on with the next when `sennit status` shows it up again, and no chunks with too few copies. Restart mounts (`systemctl restart sennitfs-mount@photos`) when nothing uses them. Should a server crash before, it comes back with the new version.

**It refuses to go back, or to leave out a version**, before it changes anything. See [a new version](servers-and-disks.md#a-new-version), also for the backup to make first.

## Removing it

`apt remove sennitfs` stops the server and unmounts. **Keys, settings and files stay**, even with `apt purge`: `/etc/sennitfs`, `/var/lib/sennitfs` and the disks are yours to delete.

## From another way of installing

The [Ansible role](ansible.md) uses this package by itself. If SennitFS ran on the machine before from another file: stop it, delete `/etc/systemd/system/sennitfs.service` and `/usr/local/bin/sennit`, which would go before those of the package, install it, and do steps 3 and 4.
