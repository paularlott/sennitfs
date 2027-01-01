# Users

A user is one person or program, with all of their access rights in one place. The servers of the cluster use [other keys](keys.md).

```bash
sennit user create anna --s3 photos,music:ro     # S3: writes photos, reads music
sennit user create backup --mount photos:ro      # mounts and NFS: reads photos
sennit user token backup                         # writes ACCESSKEY.token
sennit user access anna --s3 photos              # replaces all access that anna had
```

| Access to | How you set it | What the user signs in with |
| --- | --- | --- |
| Buckets over S3 | `--s3` | Access key and secret key. To create a new secret key: `sennit user secret`, or the button S3 key in the web UI |
| Buckets through [mounts](mount.md) and [NFS servers](nfs.md) | `--mount` | A token, which is a file from `sennit user token` or the button Mount token in the web UI |
| All buckets in both ways, and creating and deleting buckets over S3 | `--admin` | Both |
| Web UI | `--ui read` or `--ui write` | Name and password |
| The [API](api.md), for programs | `--api`, with `--ui` | An API token. To create a new one: `sennit user api-token`, or the button API token in the web UI |
| Managing the cluster with `sennit` | `--control` | The token |

- **Buckets** are separated by commas. Add `:ro` for read-only access, and use `"*"` for all buckets. By default, a user has access to none.
- **The web UI:** `read` shows the state of the cluster and all buckets, but only opens files in the user's own buckets, and can't change anything. `write` allows everything in the web UI, including giving rights to users.
- **`--api`** allows a program to do through the API what the user can do in the web UI. Removing this right ends the API token.
- **`--control`** gives the same rights as `--ui write`, on the command line. Only a token that was created after you gave this right has it. The token is revoked when you remove the right.
- **A token only exists while the user has a right that needs it.** When you remove the last such right, the token is revoked.
- **You can do all of this in the web UI too**, under Users.
- **Which files:** a user can access all files in their buckets, unless the bucket has [POSIX permissions](buckets.md#permissions). Then owner, group and mode also apply, and the user needs a uid.
- **To give access to only some folders, or without a key,** use a [bucket policy](policies.md). Policies only apply to S3.
- **Removed rights end immediately** for mounts and NFS, and new rights apply a moment later. Both take up to 2 seconds in the web UI and up to 30 seconds over S3. The user doesn't need a new token and doesn't have to sign in again. Deleting a user also revokes their token.
- **The secret key and the token are separate:** creating a new one of either leaves the other unchanged, and someone who gets hold of one can't use it for what the other allows.
- **The secret key, a generated password and the token are only shown once.** The secret key is shown when the user first gets access to a bucket over S3. A user has one token: creating a new one revokes the old one. If you want to be able to shut out machines one by one, create a user for each machine, or use [keys](keys.md).
- **Create the first user** with `sennit user create admin --admin --ui write --control`, or let the [web UI](web-ui.md) create it from a password in its configuration. This user is like any other.

## Production and development apart

Create a user for each, with its own buckets and its own token:

```bash
sennit user create prod --mount prod,shared:ro
sennit user create dev --mount dev,shared
sennit user token prod --out prod.token
sennit user token dev --out dev.token
```

- **Mount:** `sennit mount --key-file dev.token --masters ... /mnt` shows only `dev` and `shared`. Other buckets can't be mounted or opened, even by name, because the masters refuse it.
- **NFS:** set the token as the `key_file` of the [NFS server](nfs.md). Every machine in its `allow` then gets access to the buckets of that token. So run one NFS server for production and one for development, each with its own token and `allow`.
- **On a machine with a master,** the configuration has the cluster key, which opens all buckets, also for an `[nfs]` section in the same file. So give the mount or NFS server there its own configuration, with the token. Root on that machine can still read the cluster key, so development machines shouldn't be masters.
- **Changes also apply to existing mounts**, including `sennit user token dev --revoke`.

## Uid and groups

```bash
sennit user create anna --s3 team --uid 1000 --gid 1000,50
```

- **These are only used for buckets with [POSIX permissions](buckets.md#permissions).** In those buckets, S3 and the web UI use them to check access, and files that the user creates belong to them.
- **A user can have up to 16 groups.** New files get the first one. Without `--gid`, the group is the same number as the uid.
- `user access` leaves the uid and groups unchanged unless you give them. `--uid 0` removes them.
- **A mount doesn't use them.** On a mount, people have the uid that they have on that machine, and root on that machine is root. So only give a token for buckets where whoever runs the machine may see all files.

## Other commands

```bash
sennit user list
sennit user password anna        # a new password for the web UI
sennit user secret anna          # a new S3 secret key
sennit user token anna           # a new token
sennit user api-token anna       # a new API token
sennit user delete anna
```

To use the token for a mount, see [mount](mount.md). NFS itself has no tokens: the token sets what the NFS server can access, and everybody the server lets in has the same access.
