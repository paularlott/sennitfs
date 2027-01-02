# Web UI

```toml
[ui]
listen = "10.0.0.1:8080"
# tls = false   # plain HTTP, for example behind a proxy on the same machine
```

Open it with `https://`. Your browser warns that it doesn't know the certificate, as the cluster created it itself: see [HTTPS](#https).

To sign in, you need a [user](users.md) with `--ui read` or `--ui write`. Create the first user on the command line, and the others there or in the web UI:

```bash
sennit user create admin --admin --ui write --control
```

This prints the password. `admin` isn't a special account: you can rename it, change its password, or delete it once another user has full access.

**To create the first user without the command line**, set `password_file` (and `user`, if the name isn't `admin`) in `[ui]`. The user is created when somebody signs in with that name and password, if no other user has full access yet. After that the setting does nothing and you can remove it.

| Page | What it shows |
| --- | --- |
| Overview | Whether all is well, or what is wrong and for how long ([alerts](monitoring.md)), throughput and IOPS now and over the last day, and how many copies are missing |
| Servers | Chunk servers with their disks: load, how full they are, tags, drain, balance, [maintenance](change-disks-and-servers.md). Masters, and the S3, NFS and web UI servers |
| Buckets | Create and edit buckets, with their [quota](buckets.md#quota), [versions](versions.md) and [rules for deleting old files](lifecycle.md). For each bucket: its files (upload, download, delete) and [snapshots](snapshots.md) |
| Users | S3 keys, buckets, web UI access, [API](api.md) access and tokens |

- **Users with read access** see everything except the users, can only open files in their own buckets, and can't change anything.
- **The version** of the server you are connected to is at the bottom of the page once you are signed in. The page doesn't show it to anyone else.
- **To change your own password,** use the button at the top. You must then sign in again wherever else you were signed in. If you forgot your password, run `sennit user password NAME`.
- **Signing in needs an active master.** If you are already signed in, you can still see the state without one. `sennit status` works on any server.
- **Uploading** works for files, one after another. For whole folders use a mount, NFS or S3.
- **The web UI is designed to work without a mouse, with a screen reader, and on a phone.** A script checked contrast, sizes and labels against WCAG 2.2 AA. It hasn't been tried with a screen reader, or by people who depend on one.
- **Programs** can use the [API](api.md), with a token instead of a password. Its reference is at `/apidocs/`, linked at the bottom of the page.
- **You can run several web UI servers.** If they have the cluster key, signing in at one signs you in at all of them.

## HTTPS

The web UI uses HTTPS unless you set `tls = false`. Up to 0.12 it used plain HTTP unless you set `tls = true`, so after an upgrade its address starts with `https://`.

- **To get rid of the browser's warning,** have your computer [trust the cluster's authority](s3.md#https), or set `tls_cert` and `tls_key` to use a certificate from elsewhere. If you open the web UI by a name, add that name to `tls_names`.
- **Behind a proxy** such as Caddy or nginx, have the proxy connect with HTTPS. Give it `https-authority.pem` to trust, or tell it not to check the certificate if you trust the network between them. In Caddy:

  ```
  storage.example.com {
      reverse_proxy https://10.0.0.1:8080 {
          transport http {
              tls_insecure_skip_verify
          }
      }
  }
  ```

- **With `tls = false`,** passwords cross the network unencrypted.
- **`sennit dev`** uses plain HTTP, as only your own machine can reach it.
