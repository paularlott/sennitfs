# Masters

Masters store which files exist and where their chunks are. One of them is active. If it fails, another takes over in about 5 seconds.

## Adding, replacing and removing

```bash
sennit master list
sennit master add node4=10.0.0.4:7700
sennit master remove node1             # asks first. Also for a master that is permanently lost
```

1. **Start the new master first.** Its configuration needs a `[master]` section, a unique name, the existing masters in `masters`, and `advertise` if the others can't reach it at `listen`. It then waits to be added.
2. **Add it.** It copies the metadata first, and the command shows the progress.
3. **Change one master at a time.** To replace a dead master, remove it first and then add the new one.

- **Have 1, 3 or 5 masters.** Three keep working when one is down, five when two are. With two, nothing can be written when either is down, until it is back or you [continue with the other](#continuing-with-one-master). So when you go from one to three, add the third right after the second.
- **`masters` in the configuration is only the list of masters to connect to.** The masters themselves store who the masters are, and all other parts ask them. So you don't have to edit or restart anything after a change, as long as a process can still reach one address in its list, or one it has learned since. Update the list in the files when it suits you: after a restart, a process without a data folder, such as a mount, knows only the masters in that list.
- **A new cluster starts with that list**, and only then must it be the same on every master.
- **To move a master to another address,** start it there, and then run `sennit master add NAME=NEW`.
- **You can stop a master after removing it.** If you add it again, it copies all the metadata again, under its old name.

## Continuing with one master

Too few masters can be left for one to be active: one of two, or one of three. If the others won't come back, make the one that is left the only master. **First make sure that the others are switched off and stay off.** Then, on the machine of the one that is left:

```bash
sudo systemctl stop sennitfs
sudo -u sennit sennit master promote
sudo systemctl start sennitfs
```

The command refuses if another master responds. It shows which masters don't, how recent this master's data is and whether anything can be missing, and asks for confirmation.

- **One of two masters has every confirmed change,** so nothing is lost. Programs on mounts that kept running wait meanwhile, and then continue.
- **One of three or more** may lack the last changes, as the other masters could confirm them without it. Then restart S3 and NFS servers and remount all mounts. If several masters are left, stop them all, run the command on each and answer no, and then promote the one with the newest last change.
- **After a power cut on that machine,** changes from the last second or so before it may be missing. The command says so.
- **Until you add another master,** this machine's disk has the only copy of the metadata.
- **If a lost master comes back,** it notices that the cluster continued without it, and takes no part. Its disks with chunks are used again as usual. To have it as a master again, stop SennitFS there, move the folder `master` in its `data` folder away, start it, and run `sennit master add`.
- **The data from before** stays in `master.before-promote` in the `data` folder. Delete it once all is well.
- Content that no file used any more at that moment is only deleted after 30 days (`rescue_wait` in `[master]`).

**Never promote both of two masters.** That makes two clusters, and the changes made in one of them will be lost.

If no master has its data any more, [start again from a backup](backup.md#starting-again-from-a-copy).

## A master from a backup of its disk

**A master restored from a backup of its disk:** start it once with `--recover-master`, so that it catches up before it takes part.
