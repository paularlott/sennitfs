# Cloning folders

`sennit clone` copies a folder about 10 times as fast as rsync, because it doesn't read or send any file content:

```bash
sennit clone --chown 33:33 --exclude .git --exclude '*.log' /mnt/latest /mnt/3.26283.0
```

- It copies the *contents* of the first folder into the second, as rsync does with a `/` at the end of the source.
- `--exclude` can be given several times and accepts rsync's patterns: `.git` anywhere, `cache/` for folders only, `/tmp` for one directly in the source, `*`, `**`, `?` and `[a-z]`. `--exclude-from FILE` reads patterns from a file, one on each line. On the command line, commas separate patterns, so put a pattern that contains a comma in a file. There is no `--include`.
- Files with the same size and time are skipped, unless you use `--all`. `--delete` deletes files that aren't in the source, but not excluded ones. `--dry-run` only shows what would be done.
- Owner and group are kept, unless you set others with `--chown` (see below). Mode, times and symbolic links are kept as well. A file with several names becomes a separate file for each name, as with `rsync -a`. Device nodes are only copied for root. Each file is either copied completely or not at all, but the copy as a whole doesn't show the source at a single moment. If the command is interrupted, run it again.
- **For root, into a new or empty folder in the same bucket, and without `--exclude`, `--dry-run` or `-v`, cloning takes well under a second**, whatever the size. The copy then shows the source at a single moment, and you can use it immediately. The masters continue to fill it in for some seconds, which `sennit status` shows.
- **With `--exclude`, cloning takes seconds**, because it then goes through the files one by one. That is still quicker than cloning everything and deleting the rest. The table shows times in seconds (lower is better) for a PHP project of 163,000 files, cloned as root. With a list of 8 excludes, 123,000 files are left:

  | | No network between | 0.2 ms round trip |
  | --- | --- | --- |
  | Everything | 0.02, 0.33 | 0.07, 0.14 |
  | With the excludes | 3.8, 4.0 | 5.5, 5.6 |
  | Everything, then `rm` of the unwanted files | 7.6, 8.0 | 32, 33 |
  | `rsync -aW` with the excludes, once | 35 | 47 |

  All parts ran on one machine, so results on real servers will differ.

## Who may do it

| | What you need | What the command can do |
| --- | --- | --- |
| Both folders under one SennitFS mount, on Linux | Nothing: no configuration, no key | What this user could do with `cp` and `rm` |
| `demo:latest`, a bucket and path (`demo::latest` is the same) | A [key](keys.md) for `admin` or `mount`, or the cluster key | Everything, in the buckets that the key is for |

- **An ordinary user** gets the files that they can read. The copies belong to that user, without setuid. The group is kept if the user is in it. Files that the user can't read, replace or delete are skipped and listed, and the command then fails at the end.
- **Root** keeps the uid and gid of every file and folder, and so does a key. `--chown USER:GROUP` sets another owner and group on the whole copy: `33:33`, `www-data:www-data`, or only one of the two with `33` or `:33`. In a container, this applies to root with the capabilities `CAP_CHOWN`, `CAP_DAC_OVERRIDE` and `CAP_FOWNER`, but not in a user namespace of its own.
- **If something else is mounted inside one of the folders**, such as a read-only `conf` in a container, the command refuses to run, because the copy would bypass that mount. Leave that folder out with `--exclude`, and the command works.
- Any path without a bucket and a colon is a path on this machine.
- **Give both folders in the same way:** both in a mount, or both as `BUCKET:PATH`. A mount can belong to another cluster than your configuration.

## To another bucket

`sennit clone site: site-test:` also works between two buckets, file by file, so it takes longer than within one. If both have the same [chunk size](buckets.md#chunk-size), the files share their content and nothing is copied. **If the chunk sizes differ, the content is read and stored again** in chunks of the new size. That takes as long as an ordinary copy, and the space is used twice.
