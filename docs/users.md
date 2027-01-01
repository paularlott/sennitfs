# Users

A user is one person or program, with all that they may do in one place. The servers of the cluster have [other keys](keys.md).

```bash
sennit user create anna --s3 photos,music:ro     # S3: writes photos, reads music
sennit user create backup --mount photos:ro      # mounts and NFS: reads photos
sennit user token backup                         # writes ACCESSKEY.token
sennit user access anna --s3 photos              # from now on this and nothing else
```

| What | How it is set | What they use for it |
| --- | --- | --- |
| Buckets over S3 | `--s3` | Access key and secret key. A new secret key: `sennit user secret`, or the button S3 key in the web UI |
| Buckets with [mounts](mount.md) and [NFS servers](nfs.md) | `--mount` | A token: a file, from `sennit user token` or the button Mount token in the web UI |
| All buckets, both ways, and making and deleting them over S3 | `--admin` | Both |
| Web UI | `--ui read` or `--ui write` | Name and password |
| Managing the cluster with `sennit` | `--control` | The token |

- **Buckets** are named by comma, with `:ro` for reading only, and `"*"` is all. None unless given.
- **The web UI:** `read` sees the state of the cluster and all buckets, and opens files only in the user's own. It changes nothing. `write` may do everything there, also give rights.
- **`--control`** is as much as `--ui write`, on the command line. A token has it if it was made after this was given, and ends when it is taken away.
- **A token is only there for who has a use for it.** When the last one is taken away, the token ends.
- **All of it is in the web UI too**, under Users.
- **Which files:** all in their buckets, unless the bucket has [POSIX permissions](buckets.md#permissions). Then owner, group and mode count too, and the user needs a uid.
- **Only some folders, or without a key:** a [bucket policy](policies.md) can say that for S3.
- **Rights that are taken away end at once** for mounts and NFS, and new ones count a moment later. In the web UI both take up to 2 seconds and over S3 up to 30, without a new token or signing in again. Deleting a user ends the token as well.
- **Secret key and token are two things:** a new one of either leaves the other as it is, and who gets hold of one can't do what the other is for.
- **Secret key, made up password and token are shown once.** The secret key is shown when the user first gets a bucket over S3. A user has one token: a new one ends the one before. For machines that should be shut out one by one, make a user for each, or [keys](keys.md).
- **The first user** is made with `sennit user create admin --admin --ui write --control`, or by the [web UI](web-ui.md) with a password in its configuration. It is a user like any other.

## Production and development apart

A user for each, with its own buckets and its own token:

```bash
sennit user create prod --mount prod,shared:ro
sennit user create dev --mount dev,shared
sennit user token prod             # writes prod.token
sennit user token dev              # writes dev.token
```

- **Mount:** `sennit mount --key-file dev.token --masters ... /mnt` shows only `dev` and `shared`. Others can't be mounted or opened, even by name: the masters refuse it.
- **NFS:** the token is the `key_file` of the [NFS server](nfs.md), and everybody in its `allow` gets the buckets of that token. So run one NFS server for production and one for development, each with its own token and `allow`.
- **On a machine with a master** the configuration has the cluster key, which opens all buckets, also for an `[nfs]` in it. So give the mount or NFS server there a configuration of its own, with the token. Root on that machine can still read the cluster key: development machines shouldn't be masters.
- **Changes count for what is mounted already**, also `sennit user token dev --revoke`.

## Uid and groups

```bash
sennit user create anna --s3 team --uid 1000 --gid 1000,50
```

- **Only for buckets with [POSIX permissions](buckets.md#permissions).** S3 and the web UI go by them there, and what the user makes belongs to them.
- **Up to 16 groups.** The first is that of new files. Without `--gid` it is the same number as the uid.
- `user access` leaves both as they are unless given. `--uid 0` takes them away.
- **A mount doesn't use them:** there, people have the uid they have on that machine, and its root is root. So give a token only for buckets whose files all may be seen by who runs the machine.

## Other commands

```bash
sennit user list
sennit user password anna        # a new one for the web UI
sennit user secret anna          # a new S3 secret key
sennit user token anna           # a new token
sennit user delete anna
```

With the token: see [mount](mount.md). NFS itself knows no tokens: the token says what the NFS server may do, and everybody the server lets in can do that.
