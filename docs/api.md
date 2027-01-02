# API

With the API, a program can do what a person can do in the [web UI](web-ui.md): see the state of the cluster, and manage servers, buckets, files, snapshots and users. Every web UI server has it, under `/api/`.

**The full reference is at `/apidocs/`** on your own web UI server, for example `https://storage.example.com:8080/apidocs/`. There is a link to it at the bottom of the web UI. It needs no sign-in and no internet connection. The same description for other tools is the OpenAPI file [openapi.yaml](../internal/ui/assets/apidocs/openapi.yaml), at `/apidocs/openapi.yaml`.

## Get started

```bash
sennit user create monitor --ui read --api     # or tick "Can use the API" in the web UI
sennit user api-token monitor                  # prints the token once
```

```bash
curl -H "Authorization: Bearer $TOKEN" \
     -H "X-SennitFS-Api-Version: 2027-01-01" \
     https://storage.example.com:8080/api/overview
```

- **Rights:** the same as the user has in the web UI. `--ui read` can't change anything and doesn't see the users. `--ui write` can do everything in the API, including giving rights to users, so treat such a token like an admin password.
- **Create a user for each program.** A user has one API token, and a new one replaces the old one. Other web UI servers take up to 2 seconds to accept a new token.
- **To stop a program,** untick **Can use the API**, or delete the user. The token ends right away on the server where you do that, and within 2 seconds on the others.
- **Keep HTTPS on** unless you trust the network, because the token is sent with each request. Programs must [trust the cluster's authority](s3.md#https).

## Versions

The header `X-SennitFS-Api-Version` says which version of the API a program was written for. It is a date. Without the header, a program gets the oldest version that the server still has. So send it always, as that version can change with an update of SennitFS.

New fields can appear in answers without a new version. Anything that could break a program gets a new version.

## What the API can't do

These need the `sennit` command: [keys](keys.md) of servers and mounts, adding and removing [masters](masters.md), the cluster key, and [backups](backup.md) of the metadata. For graphs and alerts over a long time, use the [metrics](monitoring.md). For large amounts of files, use [S3](s3.md) or a [mount](mount.md).
