# To consider next

Thoughts only: nothing here is built or tested. The order is what I would do first.

## 1. Tags for placement

Now each copy goes to another machine, and nothing else counts. More general, and simpler than fixed levels like rack and data centre:

- **Each disk has tags**, `name=value`, in the chunk server's configuration: `disk=ssd`, `rack=r1`, `dc=mel`. Those of a server count for all its disks. `machine` is there by itself.
- **Each bucket has a rule**, one line for each group of copies: `2 on dc=mel`, `1 on dc=syd`. Or `3, different rack`. Without a rule it is as now.
- **Never two copies on one machine** stays, whatever a rule says.

What it takes: the choice of servers (`internal/meta/choose.go`) works on servers and would have to on disks. Repair, evening out and draining all ask "is this chunk where it should be", so that has to be one function that all use. Changing a rule then moves data by itself, through what evens out disks now.

To decide: **what happens when a rule can't be met**, as when a data centre is down. I would accept the write if as many copies as it waits for are on different machines anywhere, show it in `status`, and put it right later. Refusing is safer for "must be in two places", so it could be a word in the rule.

Between data centres each change waits for a majority of masters. With masters in two places, the one with fewer stops when the link is down. That needs a third place, if only for one master.

## 2. Moving between tags: SSD and HDD

"To HDD when not used for 7 days, to SSD when used twice within 15 minutes" fits on top of tags: the bucket's rule names two sets of disks and the times.

- **Who knows what is used?** The chunk servers, as they are who is asked for chunks. Reads that a client's or the kernel's memory answers never arrive there, which is right: those are fast already.
- **Not in the masters.** A change of metadata for each read would cost more than it brings. Each chunk server can keep the day of the last read in its own index, 2 bytes for each chunk, and the last 15 minutes in memory. It tells the active master only of chunks that should move.
- Moving is what evening out does: copy, record, then delete the old one. It needs a limit in MB a second, and room kept free on the SSDs.
- **One copy on SSD and one on HDD** may be the better rule for many files: reads take the fast one, and it needs half the SSDs. That needs reads to prefer some copies, which is little work.
- A chunk that files in two buckets share gets the faster of the two.
- Small files are hardly worth moving: many of them fit in little space, and disks that turn are at their worst with them. A least size would help.

## 3. An identity provider, such as Quisora

From Quisora's documentation, it has all that is needed: sign-in with OpenID Connect, sign-in on another device for command lines, and `authorization_details`, JSON that an administrator gives to a user or group and that arrives in the access token.

- **UI:** sign in through the provider. Its password goes, except one for emergencies.
- **uid, gid and buckets:** `authorization_details` suits better than tags, as it has fields and is made for this: `{"type": "urn:sennit:access", "uid": 1001, "gid": 1001, "buckets": {"media": "write"}, "admin": false}`. It is in access tokens only, not in ID tokens. For other providers, a setting that says which claim holds what.
- **S3 can't take a token as it is.** Its requests are signed with a secret both sides know. AWS's answer is `AssumeRoleWithWebIdentity`: the client hands in its token and gets keys that end after an hour. AWS's own tools do that by themselves. So S3 keys would be of two kinds: these, and fixed ones for programs that know nothing else, made in the UI by whoever signed in.
- **So user management can shrink but not go.** Fixed keys have to be kept somewhere, and storage has to work when the provider doesn't, all the more if the provider keeps its data on it.
- To decide: how soon somebody who is locked out at the provider loses access. Fixed keys would need a look at the provider now and then, by SCIM or by asking about the user.
- NFS stays as it is: it takes the client machine's word for uid and gid. Only the numbers have to match.

## 4. Disks for virtual machines

- **An image file on a mount works already**, with `cache=none` in qemu. Since small changes are kept as layers it should be usable. `qemu-img bench` ran on the mount earlier; no VM was booted from it yet, so that is the first thing to try.
- **A block device** would save the way through the kernel's file system. `sennit nbd BUCKET/FILE` would be the smallest step: Linux and qemu both speak NBD, and the client has all it needs. Each disk stays a normal file, so it can be cloned with `sennit clone` in an instant, which is also a snapshot.
- **It needs a guard so that a disk isn't used twice.** The locks that exist do for that: one on the whole file, held while it is attached. Writes from one whose lock is lost are refused already.
- Discard has to make holes, so that space freed in the VM is freed here. The metadata has holes; there is no request yet to make one.
- How fast it is over the real network decides if it is worth it: each synced write waits for two or three round trips.

## Smaller things that came up

- **Locks kept by the mount** while nobody else wants them, as it does with folders. SQLite takes several for each change, and each goes to the masters now.
- Bulk delete that touches only metadata, for whole folders.
- Fair waiting for locks.
