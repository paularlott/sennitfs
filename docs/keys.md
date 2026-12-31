# Keys

For the parts of a cluster. People and programs that use it get a [user](users.md) instead.

**The cluster key**, made once with `sennit key cluster`, is the root of all others, and only masters need it. Give every other part a key of its own, so that a machine which is broken into can do no more than its part, and can be shut out:

```bash
export SENNIT_CONFIG=/etc/sennitfs/node1.toml       # one with the cluster key, for the first
sennit key create ops --role admin                # for the command line. Writes ops.key
sennit key create node4 --role chunks             # has to be named as the chunk server
sennit key create gate1 --role s3 --role nfs      # one process with two parts
sennit key create laptop --role mount --bucket photos --bucket music:ro
```

Copy the file to its machine, name it in the configuration with `key_file` in place of `cluster_key_file`, and delete it where it was made. This is all that a mount or the command line needs:

```toml
key_file = "/etc/sennitfs/laptop.key"
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
```

| Role | What it is for |
| --- | --- |
| `chunks` | A chunk server |
| `s3`, `nfs`, `mount` | Files. With `--bucket` only those buckets, and with `:ro` only for reading them |
| `ui` | The web UI: files, buckets, users and their tokens, draining |
| `admin` | The command line: all that `ui` may do, and also keys, masters and copies of the metadata |

- **`sennit key list`** shows the keys and their buckets, **`sennit key allow NAME --bucket ...`** changes the buckets at once, without a new file, and **`sennit key revoke NAME`** makes a key useless: at once with the masters, and within seconds with chunk servers. A chunk server that can't reach a master goes on with the last list it had.
- **An S3 server held to some buckets** serves only those S3 users who can do no more than it can: no admins, and nobody with access to another bucket. It makes and deletes no buckets.
- **For reading only** means no locks either, and no change of times.
- **A process with a master** needs the cluster key alone, for all its roles.
- **Moving a cluster that has the cluster key everywhere:** nothing has to be done at once, as that key goes on working for any part. Make a key for a part, change its configuration, restart it, delete the cluster key there, and go on with the next. A machine that had the cluster key could have kept it: only a new cluster has a new one.
