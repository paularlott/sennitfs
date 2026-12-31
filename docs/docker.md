# In a container

There is no published image yet. Build one for this machine, with docker, podman or Apple's container:

```bash
task container-local
```

It is called `paularlott/sennit` with the version as its tag. It runs as the user `sennit` (uid 7700), and does `sennit run --config /etc/sennitfs/sennit.toml` unless told otherwise.

## A server

Put `sennit.toml`, the cluster key and the password file of the web UI in `/etc/sennitfs`, as in [Getting started](getting-started.md#a-cluster-of-your-own), and make them readable for uid 7700:

```bash
chown -R 7700:7700 /etc/sennitfs
```

```bash
docker run -d --name sennit --restart unless-stopped --network host --stop-timeout 30 -v /etc/sennitfs:/etc/sennitfs:ro -v sennitfs:/var/lib/sennitfs -v /mnt/ssd1:/mnt/ssd1 paularlott/sennit:0.4.0
```

- **Data** belongs in volumes: `data` in `/var/lib/sennitfs`, and each disk of a chunk server in a volume or folder of its own, which uid 7700 has to own. What isn't in one is gone with the container.
- **Network:** the servers talk to each other and to clients by the addresses in the configuration, so use the machine's own network, or give the container an address that all others reach.
- **One container for each machine.** Copies are put on different machines, and two containers on one count as two unless both have the same `machine` in their [configuration](configuration.md).
- **Commands:** `docker exec -e SENNIT_CONFIG=/etc/sennitfs/sennit.toml sennit sennit status`

## A mount

That needs root in the container, and FUSE:

```bash
docker run --rm -it --user 0 --cap-add SYS_ADMIN --device /dev/fuse --security-opt apparmor=unconfined --network host -v /etc/sennitfs:/etc/sennitfs:ro --entrypoint sh paularlott/sennit:0.4.0
```

Others don't see what is mounted in there. For the machine itself, or for other containers, run `sennit mount` on the machine and give them the folder.
