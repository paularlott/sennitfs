# Web UI

```toml
[ui]
listen = "10.0.0.1:8080"
# tls = true   # HTTPS
```

Who signs in is a [user](users.md) with `--ui read` or `--ui write`. The first is made on the command line, and the others there or here:

```bash
sennit user create admin --admin --ui write --control
```

This prints the password. There is no special account: `admin` can be renamed, get another password, or be deleted once somebody else may do everything.

**To have the first user made without the command line**, give `password_file` (and `user`, if not `admin`) in `[ui]`. When somebody signs in with that name and password, and nobody may do everything yet, that user is made. After that the setting does nothing and can be removed.

| Page | What is there |
| --- | --- |
| Overview | Is all well, or what is wrong and for how long ([alerts](monitoring.md)), throughput and IOPS now and over the last day, and how many copies are missing |
| Servers | Chunk servers with their disks: load, how full, tags, drain, balance, [maintenance](change-disks-and-servers.md). Masters, and the S3, NFS and web UI servers |
| Buckets | Make and edit them, with their [quota](buckets.md#quota), [versions](versions.md) and [what is deleted when old](lifecycle.md), and for each: its files (upload, download, delete) and [snapshots](snapshots.md) |
| Users | S3 keys, buckets, web UI access and tokens |

- **Who may only read** sees all but the users, opens files only in their own buckets, and changes nothing.
- **The version** of the server whose page it is, is at the bottom once you are signed in. The page doesn't tell it to anybody else.
- **Your own password** is changed with the button at the top. Wherever else you are signed in, you have to sign in again. Forgotten: `sennit user password NAME`.
- **Signing in needs an active master.** Who is signed in already goes on seeing the state without one, and `sennit status` works on any server.
- **Uploading** is for files, one after another. For whole folders use a mount, NFS or S3.
- **Without HTTPS** passwords go over the network as they are. `tls = true` turns it on, with a certificate that browsers warn of until they [trust the cluster's authority](s3.md#https). `tls_cert` and `tls_key` are for one from elsewhere.
- **It is made to work without a mouse and with a screen reader,** and on a phone. Contrast, sizes and labels were checked against WCAG 2.2 AA by a script. A screen reader wasn't tried, nor the people who depend on one.
- Several can run, and who is signed in at one is at all, if they have the cluster key.
