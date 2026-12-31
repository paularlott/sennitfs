# Masters

They keep what files there are and where their chunks are. One of them is active; if it goes, another takes over in about 5 seconds.

## Adding, replacing and removing

```bash
sennit master list
sennit master add node4=10.0.0.4:7700
sennit master remove node1             # asks first. Also for one that is gone for good
```

1. **Start the new one first**, with a `[master]` section, a name of its own, `advertise` if `listen` isn't what the others can reach, and in `masters` those there are. It then waits to be added.
2. **Add it.** It copies the metadata first, and the command says how far it is.
3. **One at a time.** To replace a dead master, remove that first and then add the new one.

- **Have 1, 3 or 5.** Three go on when one is down, five when two are. Two are worse than one: nothing can be written when either is down, and then the dead one can't be removed either. So go on from two to three right away.
- **`masters` in the configuration is whom to ask.** The masters themselves keep who they are, and all others ask them, so nothing has to be edited or restarted after a change, as long as one address in a process's list, or one it learned since, still answers. Put the new list in the files when it suits you: a process without a data folder, such as a mount, knows only that after a restart.
- **A new cluster begins with that list**, and only then it has to be the same on each of them.
- **A master at another address:** start it there, and say so with `sennit master add NAME=NEW`.
- **A removed master** can be stopped. Added again it copies all anew, under its old name.

**A master restored from a backup of its disk:** start it once with `--recover-master`, so that it catches up before it takes part.
