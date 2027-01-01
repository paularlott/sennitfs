# Keys

For the parts of a cluster. People and programs that use it get a [user](users.md) instead.

| What runs | Its key | Made with |
| --- | --- | --- |
| Masters | The cluster key, the same file on all | `sennit key cluster`, once |
| A chunk server on a machine without a master | One of its own | `sennit key create node4 --role chunks` |
| An S3 server | One of its own. Who uses it signs in with their own [S3 key](users.md), which decides the buckets | `sennit key create gate1 --role s3` |
| An NFS server or a mount | A [user's token](users.md#production-and-development-apart), which decides the buckets | `sennit user token dev` |
| The same without a user | One of its own, held to some buckets | `sennit key create laptop --role mount --bucket photos` |
| The web UI, if not with a master | One of its own | `sennit key create web --role ui` |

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
- **Moving a cluster that has the cluster key everywhere:** nothing has to be done at once, as that key goes on working for any part. Make a key for a part, change its configuration, restart it, delete the cluster key there, and go on with the next. A machine that had the cluster key could have kept it, so [change it](#another-cluster-key) at the end.

## Another cluster key

When it may have been seen, or somebody leaves who had it. The cluster goes on working meanwhile, and mounts stay. It takes two rounds: first everybody learns the new key beside the old one, then the old one goes. All masters and chunk servers need version 0.7 or newer.

**The first round**, on a machine with a master:

```bash
sennit key rotate --config /etc/sennitfs/node1.toml
```

1. This puts a new key into the `cluster_key_file` of that machine, above the old one. Copy the file to all other machines with the cluster key, over the one there, and by a safe way such as `scp`.
2. Restart SennitFS on each of them, one after another. Wait each time until `sennit status` shows it again.
3. **All parts with keys of their own, and the tokens of users, take the new key by themselves** within a minute or so, if they run. They write it to their key file, so that has to be writable for them.
4. `sennit status` says who is still missing.

| Missing | What to do |
| --- | --- |
| A master, or another part with the cluster key | Copy the file there and restart it |
| A part that can't write its key file | Make it writable, or run `sennit key renew` with its configuration as somebody who may write it |
| A laptop that is off, or a key file for the command line | Run any `sennit` command with it, or `sennit key renew --masters ... --key-file ...` |
| A key that nobody needs any more | `sennit key revoke NAME` |

**The second round**, when the status says that the old key can go:

```bash
sennit key rotate --finish --config /etc/sennitfs/node1.toml
```

1. The file has only the new key now. Copy it to the others again, and restart each in turn.
2. **From then on the old key opens nothing**, also not on connections that were open. Who missed the change is shut out and needs a [new key](#keys). `--finish` refuses while there is anybody like that; `--force` goes on all the same.
3. Make a new [copy of the metadata](backup.md), as those from before open only with the old key. That is still in the file's name with `.old` at the end. Delete it when you don't need those copies any more. Until then it gives away what is in them, S3 secrets included.

- **Content isn't encrypted** with any of these keys, so nothing of it is written again.
- **S3 keys and passwords stay as they are.** Who had the old cluster key could have read the S3 secrets: if it was stolen, give the users [new ones](users.md) after the change.
- **Whoever had the old key** could do anything while it was good, such as make a key for themselves. Look at `sennit key list` and `sennit user list`, and revoke what you don't know.
- **People have to sign in to the web UI again.** With `tls = true`, clients that trust `https-authority.pem` need the new one: during the first round the file has both.
- **There is no way back** in the middle. Finish it, and start another one if you have to.
