# Servers and disks

Add a chunk server or a disk, or change a disk's limit, and chunks move by themselves until all disks are about equally full for their size. `sennit status` shows how much is left, and so does the web UI.

```bash
sennit server drain node2 /mnt/ssd1   # empty one disk, or leave out the folder for the whole server
sennit status                         # "nothing there is needed any more, can be taken away"
sennit server balance                 # even out now, --stop to stop it
```

By themselves chunks only move once a disk is 5 points from the average. `server balance` does it at once and more exactly, to within 0.2 points, also with `no_balance`. The web UI has a button for it.

`drain` asks first; `--yes` skips that, for scripts. In `[master]`: `balance_percent` (5) is how far from the average a disk may be before chunks move, `balance_mbps` (50) how fast they move, and `no_balance = true` switches it off.

**To take a server or disk away:** drain it, wait until `status` says it can be taken away, stop it, remove it from the configuration, and `sennit server forget NAME` if the server is gone for good.

## When something breaks

- **A chunk server is down:** reading and writing go on. After 5 minutes (`down_wait` in `[master]`) its chunks get new copies elsewhere. If it comes back, copies too many are removed later.
- **A disk died:** the same. Put in a new one with the same folder, and start the chunk server once with `--accept-new-disks`. Without that it refuses to start with an empty folder, which may be a disk that wasn't mounted.
- **All machines lost power:** the cluster starts by itself once every master is back. If one never will be, start the others once with `--trust-master-data`.
- **A master:** see [masters](masters.md). **All of them:** see [backup](backup.md).
- **Files that can't be read** as all copies are gone: `sennit repair damaged` lists them. A file whose last changes are only on chunk servers that won't come back is named by `status`; `sennit repair give-up-journal` uses it as it was last saved.

## A new version

Those with the same first two numbers (0.1.0 and 0.1.5) work together, so machines can be updated one after another. Others refuse each other: unmount, stop all, and start all with the new one. There is no way back to an older one, as it can't read what the new one stored. `sennit --version` says which it is.
