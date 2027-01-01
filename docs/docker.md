# Docker

There is no published image yet. Build one for this machine, with docker, podman or Apple's container:

```bash
task container-local
```

The image is called `paularlott/sennitfs`, and is tagged with the version and `latest`. It runs as the user `sennit` (uid 7700), and by default it runs `sennit run --config /etc/sennitfs/sennit.toml`.

## A server

Put `sennit.toml` and the cluster key in `/etc/sennitfs`, as in [Getting started](getting-started.md#set-up-a-cluster), and make them readable for uid 7700:

```bash
chown -R 7700:7700 /etc/sennitfs
```

```bash
docker run -d --name sennitfs --restart unless-stopped --network host --stop-timeout 30 -v /etc/sennitfs:/etc/sennitfs:ro -v sennitfs:/var/lib/sennitfs -v /mnt/ssd1:/mnt/ssd1 paularlott/sennitfs:latest
```

- **Keep data in volumes:** `data` in `/var/lib/sennitfs`, and each disk of a chunk server in its own volume or folder, which must belong to uid 7700. Anything that isn't in a volume is lost with the container.
- **Network:** the servers talk to each other and to clients using the addresses in the configuration. So use the machine's own network, or give the container an address that all the others can reach.
- **Run one container on each machine.** Copies are put on different machines, and two containers on one machine count as two machines unless both have the same `machine` in `[chunks]`.
- **Commands:** `docker exec sennitfs sennit status`
- **A new version:** on one machine after another, run `docker stop sennitfs` and `docker rm sennitfs`, get or build the new image, and run it as above. `latest` can be more than one version ahead, and the other machines would refuse it: see [a new version](servers-and-disks.md#a-new-version).

## A mount

A mount needs root in the container, and FUSE:

```bash
docker run --rm -it --user 0 --cap-add SYS_ADMIN --device /dev/fuse --security-opt apparmor=unconfined --network host -v /etc/sennitfs:/etc/sennitfs:ro --entrypoint sh paularlott/sennitfs:latest
```

Nothing outside the container can see what is mounted in it. To use a mount on the machine itself, or in other containers, run `sennit mount` on the machine and share the folder with the containers.
