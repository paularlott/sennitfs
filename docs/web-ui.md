# Web UI

```toml
[ui]
listen = "10.0.0.1:8080"
# user = "admin"
password_file = "/etc/sennitfs/ui-password"
# tls = true   # HTTPS
```

The account in the configuration may do everything. Others are [users](users.md) with `--ui read` or `--ui write`.

| Page | What is there |
| --- | --- |
| Overview | Is all well, or what is wrong and for how long ([alerts](monitoring.md)), throughput and IOPS now and over the last day, and how many copies are missing |
| Servers | Chunk servers with their disks: load, how full, tags, drain, balance. Masters and gateways |
| Buckets | Make and edit them, with their [quota](buckets.md#quota), and for each: its files (upload, download, delete) and [snapshots](snapshots.md) |
| Users | S3 keys, buckets, web UI access and tokens |

- **Who may only read** sees all but the users, opens files only in their own buckets, and changes nothing.
- **Uploading** is for files, one after another. For whole folders use a mount, NFS or S3.
- **Without HTTPS** passwords go over the network as they are. `tls = true` turns it on, with a certificate that browsers warn of until they [trust the cluster's authority](s3.md#https). `tls_cert` and `tls_key` are for one from elsewhere.
- **It works without a mouse and with a screen reader,** and on a phone. Contrast, sizes and labels were checked against WCAG 2.2 AA by a script, not by people who depend on them.
- Several can run, and who is signed in at one is at all, if they have the cluster key.
