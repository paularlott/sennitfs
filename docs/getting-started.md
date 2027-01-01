# Getting started

Install the `sennit` program in one of these ways:

- **Homebrew**, on macOS or Linux: `brew install paularlott/tap/sennit`
- **Debian and Ubuntu:** [the package](debian.md), which also has the services for systemd
- **Another Linux, or by hand:** unpack the zip from the [latest release](https://github.com/paularlott/sennitfs/releases/latest) and copy `sennit` to `/usr/local/bin`
- **From source:** see [Building and releasing](releasing.md)

## Try it on this machine

```bash
sennit dev
```

This starts 3 masters, 4 chunk servers with 2 disks each, 2 S3 servers and 2 NFS servers. They all run on this machine and can only be reached from it. The command prints their addresses, and Ctrl-C stops them. The data stays in `.dev`; delete that folder to start afresh. `sennit dev --single` starts a single process with one of each part instead, and keeps its data in `.dev-single`.

- **Web UI:** http://127.0.0.1:7780, user `admin`, password `sennitfs`.
- **Command line:**

  ```bash
  SENNIT_CONFIG=.dev/admin.toml sennit status
  ```

- **S3**, here with rclone and the bucket `demo`:

  ```bash
  . .dev/s3-user && rclone lsf ":s3,provider=Other,env_auth=true,endpoint='http://127.0.0.1:7790':demo"
  ```

- **Mount**, on Linux, as root:

  ```bash
  sennit mount --config .dev/mount.toml --path demo /mnt
  ```

- **NFS**, on Linux, as root:

  ```bash
  mount -t nfs -o vers=4.0,proto=tcp,port=7795 127.0.0.1:/demo /mnt
  ```

To see a failover, find the active master with `status`, pause its process with `kill -STOP`, and keep using the files. Pause the process rather than killing it, because `dev` stops everything if one of its processes ends.

## Set up a cluster

**Start with one machine or with three.** You can add more while the cluster is in use. Two machines are worse than one: if either is down, nothing can be written.

**On Debian and Ubuntu** you can install [a package](debian.md) that includes the systemd service. It replaces steps 1 to 3.

1. **Create the cluster key**, once, on the first machine. It is the root of all other keys, so keep a copy somewhere safe.

   ```bash
   mkdir -p /etc/sennitfs && sennit key cluster > /etc/sennitfs/key && chmod 600 /etc/sennitfs/key
   ```

2. **Write `/etc/sennitfs/sennit.toml`.** This is all that a single machine needs:

   ```toml
   name = "node1"
   cluster_key_file = "/etc/sennitfs/key"
   masters = ["node1=10.0.0.1:7700"]
   data = "/var/lib/sennitfs"
   listen = "10.0.0.1:7700"

   [master]

   [chunks]
   disks = ["/mnt/ssd1=100GB"]   # how much to use, or without =: all but a little

   [s3]                          # and [nfs], if you need them
   listen = "10.0.0.1:9000"

   [ui]
   listen = "10.0.0.1:8080"
   ```

   With three machines, each has the same file with its own `name` and addresses, and a copy of the cluster key. `masters` lists all three: `["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]`.

3. **Start SennitFS** on each machine:

   ```bash
   sennit run
   ```

   With systemd:

   ```ini
   [Unit]
   Description=SennitFS
   After=network-online.target
   Wants=network-online.target

   [Service]
   ExecStart=/usr/local/sennit run --config /etc/sennitfs/sennit.toml
   Restart=always
   LimitNOFILE=65536

   [Install]
   WantedBy=multi-user.target
   ```

   [Ansible](ansible.md) can also do steps 2 and 3 on all machines, and later the upgrades.

4. **Create an admin user** for yourself, with full rights. This prints a password for the web UI and keys for S3. They are only shown once:

   ```bash
   sennit user create admin --admin --ui write --control
   ```

5. **Check the cluster**, then create a bucket and a user who can access it:

   ```bash
   sennit status
   sennit bucket create photos
   sennit user create anna --s3 photos
   ```

   You can do all of this in the web UI too. **Keep the cluster key on the servers only.** People and programs have their own keys. For S3, they use the keys that were printed. For mounts and NFS servers, they use a [token](users.md): `sennit user access anna --s3 photos --mount photos`, then `sennit user token anna`.

**With one machine, there is no second copy of anything**, and `sennit status` and the web UI say so. If its disks are lost, all data is lost. New buckets get one copy while all chunk servers are on one machine, and two copies after that. From the start, use an address that other machines can reach. To grow, start more machines with chunk servers, then add [more masters](masters.md), and raise the number of copies: `sennit bucket set photos --copies 2`. The cluster immediately starts to create the missing copies.

## Next

**Before you rely on the cluster:** read the [production checklist](production.md).

[Buckets](buckets.md) · [S3](s3.md) · [Mount](mount.md) · [NFS](nfs.md) · [Users](users.md) · [Snapshots](snapshots.md)
