# Copying within the storage

`sennit clone` copies a folder about 10 times as fast as rsync, as no content is read or sent:

```bash
sennit clone --chown 33:33 --exclude .git --exclude '*.log' /mnt/latest /mnt/3.26283.0
```

- It copies what is *in* the first folder into the second, as rsync does with a `/` at the end of the source.
- `--exclude` can be given several times and takes rsync's patterns: `.git` anywhere, `cache/` for folders only, `/tmp` for one directly in the source, `*`, `**`, `?` and `[a-z]`. `--exclude-from FILE` has one on each line. A comma separates patterns, so one with a comma in it has to be in a file. There is no `--include`.
- Files with the same size and time are left as they are, or copied as well with `--all`. `--delete` deletes what isn't in the source, but not what is excluded. `--dry-run` only shows what would be done.
- Owner and group are kept, unless `--chown` says otherwise (see below). Mode, times and symbolic links are kept as well. A file with several names becomes a file for each, as with `rsync -a`. Device nodes are only copied for root. Each file is there whole or not at all, but the copy as a whole isn't one moment of the source. If it is interrupted, run it again.
- **For root, into a new or empty folder in the same bucket, and without `--exclude`, `--dry-run` or `-v`, it takes well under a second** whatever the size, and the copy is one moment of the source. It can be used at once. The masters go on filling it for some seconds, which `sennit status` shows.
- **With `--exclude` it takes seconds**, as it then goes through the files one by one. That is still quicker than to clone all and delete the rest. A PHP project of 163,000 files, of which 123,000 are left with a list of 8 excludes, as root, in seconds (lower is better):

  | | No network between | 0.2 ms there and back |
  | --- | --- | --- |
  | All of it | 0.02, 0.33 | 0.07, 0.14 |
  | With the excludes | 3.8, 4.0 | 5.5, 5.6 |
  | All of it, and then `rm` of what isn't wanted | 7.6, 8.0 | 32, 33 |
  | `rsync -aW` with the excludes, once | 34 | 46 |

  All parts ran on one machine, so real servers will differ.

## Who may do it

| | What is needed | What it may do |
| --- | --- | --- |
| Both folders under one SennitFS mount, on Linux | Nothing: no configuration, no key | What this user could do with `cp` and `rm` |
| `demo:latest`, a bucket and path as in `knot file copy` (`demo::latest` is the same) | A [key](keys.md) for `admin` or `mount`, or the cluster key | Everything, in the buckets the key is for |

- **An ordinary user** gets the files they may read, and the copies belong to them, without setuid. What they may not read, replace or delete is left and named, and the command then fails at the end. The group is kept if they are in it.
- **Root** keeps the uid and gid of every file and folder, and so does a key. `--chown USER:GROUP` forces all of the copy to others: `33:33`, `www-data:www-data`, or only one of the two with `33` or `:33`. In a container that is so for root with the capabilities for it (`CAP_CHOWN`, `CAP_DAC_OVERRIDE` and `CAP_FOWNER`), and not in a user namespace of its own.
- **If something else is mounted inside one of the folders**, such as a read-only `conf` in a container, it is refused, as the copy would get past that. Leave that folder out with `--exclude`, and it works.
- Anything without a bucket and a colon is a path on this machine.
