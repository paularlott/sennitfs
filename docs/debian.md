# Debian and Ubuntu

One package has the servers, the mount and all commands, with services for systemd. Each [release](https://github.com/paularlott/sennitfs/releases) has it for amd64 and arm64, and [`task deb`](releasing.md) builds it.

```bash
apt install ./sennitfs_0.9.2-1_amd64.deb
```

## A server

Nothing runs until there is a configuration. On each machine, as root:

1. **Write the configuration:** copy the example and change the names, addresses and disks in it. For three machines, the file has a line to use in place of `masters`.

   ```bash
   cp /usr/share/doc/sennitfs/examples/sennit.toml /etc/sennitfs/sennit.toml
   ```

2. **Create the cluster key** once, on the first machine, and copy it to the others. Keep a copy somewhere safe.

   ```bash
   sennit key cluster > /etc/sennitfs/key && chmod 600 /etc/sennitfs/key
   ```

3. **Give the disks to the user `sennit`**, which the service runs as. Do this before you start the service, for each folder in `disks`:

   ```bash
   chown -R sennit: /mnt/ssd1
   ```

4. **Start it.** From then on it starts with the machine.

   ```bash
   systemctl restart sennitfs
   ```

Then [create a user for yourself](getting-started.md#set-up-a-cluster). Commands find the configuration automatically. Run them as root or with `sudo`, since other users can't read the configuration: `sudo sennit status`. `journalctl -u sennitfs` shows the log of the service. If `sennit status` shows `permission denied` for a disk, do step 3 and restart.

A mount that starts with the machine is also a service: see [mount](mount.md#linux).

## An upgrade

Installing a new version **doesn't restart anything**, because all machines may get it at the same moment. Running processes continue with the old version. Then, on one machine after another:

```bash
systemctl restart sennitfs
```

Continue with the next machine when `sennit status` shows that this one is up again, and that no chunks have too few copies. Restart mounts (`systemctl restart sennitfs-mount@photos`) when nothing is using them. If a server crashes before you restart it, it comes back with the new version.

**The package refuses to go back to an older version, or to skip a version**, before it changes anything. See [a new version](servers-and-disks.md#a-new-version), also for the backup to make first.

## Removing it

`apt remove sennitfs` stops the server and unmounts. **Keys, settings and files stay**, even with `apt purge`. If you no longer need them, delete `/etc/sennitfs`, `/var/lib/sennitfs` and the data on the disks yourself.

## From another way of installing

The [Ansible role](ansible.md) installs this package automatically. If SennitFS was installed on the machine in another way:

1. Stop it.
2. Delete `/etc/systemd/system/sennitfs.service` and `/usr/local/bin/sennit`, which would be used instead of those in the package.
3. Install the package, and do steps 3 and 4 [above](#a-server).
