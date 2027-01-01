# Users

A user is one person or program, with all that they may do in one place, and keys of their own for S3, mounts and NFS servers. The servers of the cluster have [other keys](keys.md).

```bash
sennit user create anna --write photos --read music --ui read
sennit user token anna                       # writes ACCESSKEY.token
sennit user access anna --write photos       # from now on this and nothing else
```

| What | How it is set | What it does |
| --- | --- | --- |
| Buckets | `--read`, `--write`, `--admin` | Which ones the user can read, or read and write, over S3 and with the token. None unless given. `--admin` is all, and making and deleting them over S3 |
| Web UI | `--ui read` or `--ui write` | `read` sees the state of the cluster and all buckets, and opens files only in the user's own. It changes nothing. `write` may do everything there, also give rights. None unless given |
| Token | `sennit user token` | Their key for `sennit mount` and NFS servers, for the user's buckets. In the web UI, Token creates it, and later replaces or revokes it |
| Command line | `--control` | With their token they can manage the whole cluster with `sennit`, as much as `--ui write` can in the web UI. A token has it if it was made after this was given. Taking it away ends the token |

- **All of it is in the web UI too**, under Users.
- **Which files:** all in their buckets, unless the bucket has [POSIX permissions](buckets.md#permissions). Then owner, group and mode count too, and the user needs a uid.
- **Only some folders, or without a key:** a [bucket policy](policies.md) can say that for S3.
- **Rights change at once** for tokens, within 2 seconds in the web UI and within 30 over S3, without a new token or signing in again. Deleting a user ends the token as well.
- **Secret key or token:** S3 programs sign in with the access key and the secret key. Mounts, NFS servers and the command line use the token, a file. A new one of either leaves the other as it is.
- **Secret key, made up password and token are shown once.** A user has one token: a new one ends the one before. For machines that should be shut out one by one, make a user for each, or [keys](keys.md).
- **The first user** is made with `sennit user create admin --admin --ui write --control`, or by the [web UI](web-ui.md) with a password in its configuration. It is a user like any other.

## Uid and groups

```bash
sennit user create anna --write team --uid 1000 --gid 1000,50
```

- **Only for buckets with [POSIX permissions](buckets.md#permissions).** S3 and the web UI go by them there, and what the user makes belongs to them.
- **Up to 16 groups.** The first is that of new files. Without `--gid` it is the same number as the uid.
- `user access` leaves both as they are unless given. `--uid 0` takes them away.
- **A mount doesn't use them:** there, people have the uid they have on that machine, and its root is root. So give a token only for buckets whose files all may be seen by who runs the machine.

## Other commands

```bash
sennit user list
sennit user password anna        # a new one for the web UI
sennit user delete anna
```

With the token: see [mount](mount.md). NFS itself knows no tokens: the token says what the NFS server may do, and everybody the server lets in can do that.
