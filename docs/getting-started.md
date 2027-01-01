# Getting started

You need Go 1.27.5 or later, for its security fixes.

```bash
go build -o bin/sennit ./cmd/sennit
```

## Look at one on this machine

```bash
bin/sennit dev
```

This starts 3 masters, 4 chunk servers with 2 disks each, 2 S3 servers and 2 NFS servers, all on this machine and only reachable from it. It prints their addresses. Ctrl-C stops them. The data stays in `.dev`; delete that folder to start afresh. `bin/sennit dev --single` starts one process that does all of it once, with its data in `.dev-single`.

- **Web UI:** http://127.0.0.1:7780, user `admin`, password `sennitfs`.
- **Command line:**

  ```bash
  SENNIT_CONFIG=.dev/admin.toml bin/sennit status
  ```

- **S3**, here with rclone and the bucket `demo`:

  ```bash
  . .dev/s3-user && rclone lsf ":s3,provider=Other,env_auth=true,endpoint='http://127.0.0.1:7790':demo"
  ```

- **Mount**, on Linux, as root:

  ```bash
  bin/sennit mount --config .dev/mount.toml --path demo /mnt
  ```

- **NFS**, on Linux, as root:

  ```bash
  mount -t nfs -o vers=4.0,proto=tcp,port=7795 127.0.0.1:/demo /mnt
  ```

To see a failover, find the active master with `status`, pause its process with `kill -STOP`, and go on using the files. (`dev` stops everything if one of its processes ends, so pause it rather than kill it.)

## A cluster of your own

**Begin with one machine, or with three.** It can grow while it is used. Two are worse than one: nothing can be written when either is down.

**On Debian and Ubuntu** there is [a package](debian.md) with the service in it, which takes the place of steps 1 to 3.

1. **Make the cluster key**, once, on the first machine. It is the root of all other keys, so keep a copy somewhere safe.

   ```bash
   mkdir -p /etc/sennitfs && sennit key cluster > /etc/sennitfs/key && chmod 600 /etc/sennitfs/key
   ```

2. **Write `/etc/sennitfs/sennit.toml`.** This is all that one machine needs:

   ```toml
   name = "node1"
   cluster_key_file = "/etc/sennitfs/key"
   masters = ["node1=10.0.0.1:7700"]
   data = "/var/lib/sennitfs"
   listen = "10.0.0.1:7700"

   [master]

   [chunks]
   disks = ["/mnt/ssd1=100GB"]   # how much to use, or without =: all but a little

   [s3]                          # and [nfs], as you need them
   listen = "10.0.0.1:9000"

   [ui]
   listen = "10.0.0.1:8080"
   ```

   With three machines each has the same, with its own `name` and addresses, a copy of the cluster key, and in `masters` all three: `["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]`.

3. **Start it**, on each:

   ```bash
   sennit run --config /etc/sennitfs/sennit.toml
   ```

   With systemd:

   ```ini
   [Unit]
   Description=SennitFS
   After=network-online.target
   Wants=network-online.target

   [Service]
   ExecStart=/usr/local/bin/sennit run --config /etc/sennitfs/sennit.toml
   Restart=always
   LimitNOFILE=65536

   [Install]
   WantedBy=multi-user.target
   ```

   Or have [Ansible](ansible.md) do steps 2 and 3 on all machines, and the upgrades later.

4. **Make yourself a user** who may do everything. This prints a password for the web UI and keys for S3, once:

   ```bash
   export SENNIT_CONFIG=/etc/sennitfs/sennit.toml
   sennit user create admin --admin --ui write --control
   ```

5. **Look at it**, make a bucket and somebody who may use it:

   ```bash
   sennit status
   sennit bucket create photos
   sennit user create anna --s3 photos
   ```

   All of this can be done in the web UI too. **The cluster key stays with the servers.** People and programs have keys of their own: for S3 those that were printed, for mounts and NFS servers a [token](users.md): `sennit user access anna --s3 photos --mount photos`, then `sennit user token anna`.

**With one machine nothing is there twice**, and `sennit status` and the web UI say so: if its disks are lost, all is lost. New buckets get one copy while all chunk servers are on one machine, and two after that. Use an address that other machines can reach from the start. To grow, start more machines with chunk servers, then [more masters](masters.md), and raise the copies: `sennit bucket set photos --copies 2`. The missing ones are made at once.

## Next

**Before much depends on it:** [For production](production.md).

[Buckets](buckets.md) · [S3](s3.md) · [Mount](mount.md) · [NFS](nfs.md) · [Users](users.md) · [Snapshots](snapshots.md)
