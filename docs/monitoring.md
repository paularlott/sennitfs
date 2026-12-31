# Monitoring and alerts

Three ways to hear that something is wrong, which don't need each other:

| | For whom | Set up in |
| --- | --- | --- |
| [Alerts](#alerts-by-email-and-webhook) by email and webhook | People. The active master tells them | `[alerts]` |
| [`sennit status --check`](#sennit-status---check) | Nagios, Icinga, a cron job | nothing |
| [Metrics and health checks](#metrics-and-health-checks) | Prometheus, a load balancer, an orchestrator | `[metrics]` |

**Alerts can't say that no master is active**, or that the whole site is without power, as then there is nobody to send them. For that have something outside the cluster watch it, with either of the other two.

## Alerts by email and webhook

The same on **all** machines with a master, as any of them may be the active one some day:

```toml
[alerts]
email_to = ["ops@example.com", "Night shift <night@example.com>"]
email_from = "SennitFS <sennit@example.com>"
smtp_server = "mail.example.com:587"
smtp_user = "sennit"
smtp_password_file = "/etc/sennitfs/smtp-password"

webhook_url_file = "/etc/sennitfs/webhook-url"
webhook_secret_file = "/etc/sennitfs/webhook-secret"   # optional, to sign what is sent
```

Either alone is enough. Restart the masters one after another, and try it:

```bash
sennit alert test          # the active master sends a test
sennit alert test --all    # each master does: can all of them reach the mail server?
```

| Setting | | If not set |
| --- | --- | --- |
| `smtp_security` | `starttls`, `tls` (from the start) or `off` | `starttls`, and `tls` for port 465 |
| `ca_file` | Certificates of authorities to trust besides the system's, for a mail server or webhook of your own | |
| `down_after` | How long a master, chunk server or disk is down before that is an alert | `2m` |
| `copies_after` | How long chunks have too few copies, or messages can't be sent | `30m` |
| `remind_every` | Reminders of what goes on, `24h` at least | `24h` |
| `disk_full`, `cluster_full` | Percent in use of one disk, and of all together | `90`, `85` |
| `quota_full` | Percent of a bucket's quota | `90` |

- **Certificates are always checked.** With `starttls` nothing is sent to a server that doesn't offer it, and a password never goes over a connection that isn't encrypted.
- **Secrets** are the password, the webhook's secret, and its address, as many of those have a key in them. Each can be in the file as `smtp_password`, `webhook_url` and `webhook_secret`, in a file of its own as above, or in the environment as `SENNIT_ALERTS_SMTP_PASSWORD`, `SENNIT_ALERTS_WEBHOOK_URL` and `SENNIT_ALERTS_WEBHOOK_SECRET`. They aren't logged or shown.

### What there is an alert for

| Kind | When | After | Level |
| --- | --- | --- | --- |
| `master` | One can't be reached, or no longer takes part | 2 min. | bad |
| `server` | A chunk server is down | 2 min. | bad |
| `disk` | One is broken or missing, on a server that is up | 2 min. | bad |
| `lost` | Chunks in use have no copy anywhere | at once | bad |
| `copies` | Chunks have too few copies | 30 min. | bad |
| `damaged` | Damaged copies were found, for a day. Bad if there is no good one | at once | warn or bad |
| `stuck` | Files can't be used until a chunk server is back | 5 min. | bad |
| `full` | Something can't be written, as [too few servers have room](servers-and-disks.md#when-it-is-full) or the masters' disks are full | 2 min. | bad |
| `diskfull` | A disk is 90% full. Bad from 97% | 10 min. | warn or bad |
| `masterfull` | A master's disk has less than 512 MiB left. Bad below 256 MiB | 10 min. | warn or bad |
| `space` | All disks together are 85% full. Bad from 95% | 10 min. | warn or bad |
| `quota` | A bucket has 90% of its quota. Bad when it has all | 10 min. | warn or bad |
| `snapshot` | A scheduled snapshot isn't made | 15 min. | warn |
| `clock` | A machine's clock is over 5 s from the active master's | 5 min. | warn |
| `version` | Masters and chunk servers have different versions | 1 hour | warn |
| `sending` | Messages can't be sent. Said by the other way, `status` and the web UI | 30 min. | warn |

`sennit status` and the web UI's overview show them too, also without `[alerts]`.

### When a message comes

- **One when it starts, one when it is over.** What begins within 30 seconds comes in one message.
- **It is over once it was gone for 5 minutes.** If it comes back within an hour of that, 10 minutes the next time, then 20, up to an hour. So something that comes and goes is one alert and not a hundred.
- **A warning that gets worse** is told again. One that gets better isn't.
- **What goes on** is in each message, and once a day in one of its own if there was none.
- **Another master takes over:** it knows what was told and doesn't repeat it. Masters give each other that list after each change. If the active one dies in the moment between sending and that, a message comes twice. It isn't in the log that a majority writes: an older master wouldn't know that kind of entry, which matters while a cluster is updated, and a message that comes twice does no harm.
- **It can't be sent:** it is tried again after 10 seconds, then after longer and longer, up to 15 minutes. What is sent in the end says what is true then. Nothing else waits for it.

### The webhook

A `POST` with JSON. Any answer from 200 to 299 is fine, and it isn't redirected.

```json
{
  "text": "SennitFS: Chunk server node2 is down\n\nNew:\n- Problem: Chunk server node2 is down. Since ...",
  "subject": "SennitFS: Chunk server node2 is down",
  "master": "node1",
  "time": "2026-01-02T03:04:05Z",
  "test": false,
  "new": [{"key": "server/node2", "kind": "server", "level": "bad", "text": "Chunk server node2 is down.", "since": "2026-01-02T03:02:01Z"}],
  "over": [],
  "still": []
}
```

- Chats that take a message with a `text`, such as Slack or Mattermost, can show it as it is.
- What is in `over` also has `until`. `key` stays the same from its start to its end.
- **With a secret** there are two headers more. `X-SennitFS-Time` has Unix seconds, and `X-SennitFS-Signature` has `sha256=` and the HMAC-SHA256, in hex, of that time, a dot and the body. Refuse a time that is more than a few minutes away, so that nobody can send an old message again:

```python
want = "sha256=" + hmac.new(secret, time.encode() + b"." + body, hashlib.sha256).hexdigest()
ok = hmac.compare_digest(want, signature) and abs(now - int(time)) < 300
```

## sennit status --check

```
$ sennit status --check
SENNITFS CRITICAL: Chunk server node2 is down. | masters_up=3;;;0;3 servers_up=2;;;0;3 chunks_under=0 chunks_lost=0 used=41.0%
```

| Exit code | |
| --- | --- |
| 0 | All is well |
| 1 | Only warnings |
| 2 | A problem, or no active master answers |
| 3 | It can't be told: no configuration, no key, another version |

It finds the same as the alerts do, with the same limits, but says it at once: how often something has to be wrong is up to who watches. It waits 15 seconds for an answer, or `--timeout`. It needs a [key](keys.md) that may ask for the status, and the masters, as any command does.

```
define command {
    command_name  check_sennitfs
    command_line  /usr/local/bin/sennit status --check --config /etc/sennitfs/admin.toml
}
```

## Metrics and health checks

Off unless this is there. It works in each process of `sennit run`, whatever its roles:

```toml
[metrics]
listen = "10.0.0.1:7790"
token_file = "/etc/sennitfs/metrics-token"   # or SENNIT_METRICS_TOKEN
# tls = true   # HTTPS, or tls_cert and tls_key: see s3.md
```

**It needs a token unless `listen` is an address of the machine itself**, such as `127.0.0.1:7790`. Without one it refuses to start: metrics have the names of servers, disks and buckets and how much is in them, which not everybody on a network should see. `open = true` allows it all the same, for a network where they may. Without [HTTPS](s3.md#https) the token goes over the network as it is.

| Path | Token | |
| --- | --- | --- |
| `/metrics` | yes | For Prometheus, in its text format |
| `/livez` | no | 200, or 503 if this process has to be restarted: its master gave up |
| `/readyz` | no | 200 if it can do its work, or 503 and why: it is starting, no active master is known to it, none of its disks works |

Restart by `/livez` only. A process that isn't ready mostly waits for others, and restarting it makes that longer.

```yaml
scrape_configs:
  - job_name: sennitfs
    authorization:
      credentials_file: /etc/prometheus/sennitfs-token
    static_configs:
      - targets: ["10.0.0.1:7790", "10.0.0.2:7790", "10.0.0.3:7790"]
```

A scrape costs the masters nothing: it shows what the active one saw when it looked last, at most some 10 seconds ago, and what processes count anyway.

### The cluster

Only the active master has these, so each is there once. After another takes over they come from its process: leave out `instance` in queries, as in `max without (instance) (...)`.

| `sennit_cluster_` | |
| --- | --- |
| `seen_timestamp_seconds` | When the active master looked last |
| `master_up`, `master_behind_entries` `{master}` | |
| `server_up`, `server_draining` `{server}` | |
| `server_bytes_total`, `server_operations_total` `{server,what}` | Read, written and copied |
| `disk_up`, `disk_size_bytes`, `disk_free_bytes`, `disk_used_bytes`, `disk_chunks` `{server,disk}` | |
| `checked_timestamp_seconds`, `chunks` | The last look through all chunks |
| `chunks_in_state` `{state}` | `under` and `over` for too few and too many copies, `lost`, `misplaced`, `unused`, `archived` |
| `chunks_waiting`, `chunks_repairing`, `copies_total` `{what}` | Copies made, removed, placed, damaged. From 0 with each active master |
| `balance_left_bytes`, `drain_left_chunks` `{server,disk}` | What is left to move |
| `files_locked`, `files_stuck` | |
| `buckets` | How many |
| `bucket_size_bytes`, `bucket_files`, `bucket_quota_bytes` `{bucket}` | For 200 buckets at most: those with a quota first, then the largest |
| `alerts` `{kind,level}` | The [alerts](#what-there-is-an-alert-for) there are |

### Each process

| | |
| --- | --- |
| `sennit_build_info` `{version,goversion}`, `sennit_role` `{role}` | Always 1 |
| `sennit_master_active`, `sennit_master_epoch`, `sennit_master_last_entry`, `sennit_master_applied_entry` | A master |
| `sennit_master_requests_total` `{what}` | What it answered as the active one |
| `sennit_chunks_bytes_total`, `sennit_chunks_operations_total` `{what}` | A chunk server |
| `sennit_http_requests_total` `{server,method,code}`, `sennit_http_request_seconds` (a histogram), `sennit_http_requests_in_flight`, `sennit_http_received_bytes_total`, `sennit_http_sent_bytes_total` | S3 (`server="s3"`) and the web UI (`"ui"`) |
| `sennit_operations_total`, `sennit_operation_seconds_total` `{op}` | What it asked of masters and chunk servers. Divided, how long one takes |
| `sennit_upload_memory_bytes` `{role}` | Memory that uploads through S3 and the web UI hold of the 128 MiB they share. When all of it is in use, uploads go on in smaller steps |
| `go_goroutines`, `go_memstats_*`, `go_gc_cycles_total`, `process_start_time_seconds`, `process_cpu_seconds_total` | |

There are none for NFS requests by themselves, and none for mounts, which are processes of their own.

### Rules to begin with

```yaml
groups:
  - name: sennitfs
    rules:
      - alert: SennitFSNoActiveMaster
        expr: absent(sennit_master_active == 1)
        for: 1m
      - alert: SennitFSProblem
        expr: max without (instance) (sennit_cluster_alerts{level="bad"}) > 0
      - alert: SennitFSProcessDown
        expr: up{job="sennitfs"} == 0
        for: 5m
```

The first is what alerts from the cluster itself can't tell.
