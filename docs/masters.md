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

- **Have 1, 3 or 5 masters.** Three keep working when one is down, five when two are. Two are worse than one: nothing can be written when either is down, and then the dead one can't be removed either. So when you go from one to three, add the third right after the second.
- **`masters` in the configuration is only the list of masters to connect to.** The masters themselves store who the masters are, and all other parts ask them. So you don't have to edit or restart anything after a change, as long as a process can still reach one address in its list, or one it has learned since. Update the list in the files when it suits you: after a restart, a process without a data folder, such as a mount, knows only the masters in that list.
- **A new cluster starts with that list**, and only then must it be the same on every master.
- **To move a master to another address,** start it there, and then run `sennit master add NAME=NEW`.
- **You can stop a master after removing it.** If you add it again, it copies all the metadata again, under its old name.

**A master restored from a backup of its disk:** start it once with `--recover-master`, so that it catches up before it takes part.
