# Keys

Keys are for the parts of a cluster. People and programs that use the cluster get a [user](users.md) instead.

| What runs | Its key | Created with |
| --- | --- | --- |
| Masters | The cluster key, the same file on all | `sennit key cluster`, once |
| A chunk server on a machine without a master | A key of its own | `sennit key create node4 --role chunks` |
| An S3 server | A key of its own. Its clients sign in with their own [S3 key](users.md), which decides the buckets | `sennit key create gate1 --role s3` |
| An NFS server or a mount | A [user's token](users.md#production-and-development-apart), which decides the buckets | `sennit user token dev` |
| An NFS server or a mount, without a user | A key of its own, limited to some buckets | `sennit key create laptop --role mount --bucket photos` |
| The web UI, if not with a master | A key of its own | `sennit key create web --role ui` |

**The cluster key**, created once with `sennit key cluster`, is the root of all other keys, and only masters need it. Give every other part its own key. Then a machine that is broken into can do no more than its part is allowed to, and you can shut it out. Create these keys on a machine with a master, as its configuration has the cluster key:

```bash
sennit key create ops --role admin                # for the command line. Writes ops.key
sennit key create node4 --role chunks             # must have the same name as the chunk server
sennit key create gate1 --role s3 --role nfs      # one process with two roles
sennit key create laptop --role mount --bucket photos --bucket music:ro
```

Copy the file to its machine, set it as `key_file` in the configuration in place of `cluster_key_file`, and delete it where it was created. A mount or the command line needs only this:

```toml
key_file = "/etc/sennitfs/laptop.key"
masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
```

| Role | What it is for |
| --- | --- |
| `chunks` | A chunk server |
| `s3`, `nfs`, `mount` | Files. With `--bucket` only in those buckets, and with `:ro` read only |
| `ui` | The web UI: files, buckets, users and their tokens, draining |
| `admin` | The command line: everything that `ui` may do, and also keys, masters and backups of the metadata |

- **`sennit key list`** shows the keys and their buckets.
- **`sennit key allow NAME --bucket ...`** changes the buckets immediately, without a new file.
- **`sennit key revoke NAME`** revokes a key. The masters refuse it immediately, and chunk servers within seconds. A chunk server that can't reach a master keeps using the last list of keys it had.
- **An S3 server whose key is limited to some buckets** only serves S3 users who have no more access than the key has: no admins, and nobody with access to another bucket. It can't create or delete buckets.
- **Read only** also means no locks, and no changes to file times.
- **A process with a master** needs only the cluster key, for all its roles.
- **If your cluster has the cluster key everywhere,** you don't have to change everything at the same time, as that key keeps working for any part. For each part, create a key, change its configuration, restart it, and delete the cluster key there. Then continue with the next part. A machine that had the cluster key could have kept it, so [change it](#another-cluster-key) at the end.

## Another cluster key

Change the cluster key when somebody may have seen it, or when somebody who had it leaves. The cluster keeps working while you do this, and mounts stay mounted. It takes two rounds: first every part learns the new key beside the old one, then the old key is removed. All masters and chunk servers need version 0.7 or newer.

**The first round**, on a machine with a master:

```bash
sennit key rotate
```

1. This adds a new key to the `cluster_key_file` of that machine, above the old one. Copy the file to all other machines with the cluster key, replacing the file there. Use a safe way to copy it, such as `scp`.
2. Restart SennitFS on each of them, one after another. Each time, wait until `sennit status` shows the machine again.
3. **All parts with their own keys, and the tokens of users, get the new key automatically** within about a minute, if they are running. They write it to their key file, so they must be able to write to that file.
4. `sennit status` shows which parts don't have the new key yet.

| Missing | What to do |
| --- | --- |
| A master, or another part with the cluster key | Copy the file there and restart it |
| A part that can't write its key file | Make the file writable, or run `sennit key renew` with its configuration as a user who may write it |
| A laptop that is off, or a key file for the command line | Run any `sennit` command with it, or `sennit key renew --masters ... --key-file ...` |
| A key that nobody needs any more | `sennit key revoke NAME` |

**The second round**, when the status says that you can remove the old key:

```bash
sennit key rotate --finish
```

1. The file now has only the new key. Copy it to the other machines again, and restart each in turn.
2. **From then on the old key no longer works**, not even on connections that were already open. Any part that missed the change is shut out and needs a [new key](#keys). `--finish` refuses while there is any such part. `--force` continues anyway.
3. Make a new [backup of the metadata](backup.md), as older backups can only be opened with the old key. The old key is still on the machine, in a file with the same name and `.old` at the end. Delete that file when you no longer need those backups. Until then, anyone who gets the old key can use it to read what is in them, including the S3 secrets.

- **The content of files isn't encrypted** with any of these keys, so none of it has to be written again.
- **S3 keys and passwords don't change.** Anyone who had the old cluster key could have read the S3 secrets. If the key was stolen, give the users [new ones](users.md) after the change.
- **Anyone who had the old key** could do anything while it was valid, such as create a key for themselves. Check `sennit key list` and `sennit user list`, and revoke anything you don't recognise.
- **People must sign in to the web UI again.** With `tls = true`, clients that trust `https-authority.pem` need the new one. During the first round the file has both.
- **You can't go back** in the middle. Finish the change, and start another one if you have to.
