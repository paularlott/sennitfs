# Monitoring and alerts

There are three ways to find out that something is wrong. You can use any of them without the others:

| | For whom | Set up in |
| --- | --- | --- |
| [Alerts](#alerts-by-email-and-webhook) by email and webhook | People. The active master sends them | `[alerts]` |
| [`sennit status --check`](#sennit-status---check) | Nagios, Icinga, a cron job | nothing |
| [Metrics and health checks](#metrics-and-health-checks) | Prometheus, a load balancer, an orchestrator | `[metrics]` |

**Alerts can't tell you that no master is active**, or that the whole site has lost power, as there is then nothing left to send them. For that, have something outside the cluster watch it, using either of the other two ways.

## Alerts by email and webhook

Use the same settings on **all** machines with a master, as any master can become the active one:

```toml
[alerts]
email_to = ["ops@example.com", "Night shift <night@example.com>"]
email_from = "SennitFS <sennit@example.com>"
smtp_server = "mail.example.com:587"
smtp_user = "sennit"
smtp_password_file = "/etc/sennitfs/smtp-password"

webhook_url_file = "/etc/sennitfs/webhook-url"
webhook_secret_file = "/etc/sennitfs/webhook-secret"   # optional, to sign the messages
```

You can use only email or only the webhook. Restart the masters one after another, and test the alerts:

```bash
sennit alert test          # the active master sends a test
sennit alert test --all    # every master sends one, to check that all of them can reach the mail server
```

| Setting | | Default |
| --- | --- | --- |
| `smtp_security` | Encryption for the mail server: `starttls`, `tls` (from the start) or `off` | `starttls`, and `tls` for port 465 |
| `ca_file` | File with CA certificates to trust for your own mail server or webhook, in addition to the system's | |
| `down_after` | Alert when a master, chunk server or disk is down for this long | `2m` |
| `copies_after` | Alert when chunks have too few copies, or messages can't be sent, for this long | `30m` |
| `remind_every` | How often to send a reminder while a problem continues, `24h` or more | `24h` |
| `disk_full`, `cluster_full` | Alert when a disk, or all disks together, are this percentage full | `90`, `85` |
| `quota_full` | Alert when a bucket has used this percentage of its quota | `90` |

- **Certificates are always checked.** With `starttls`, nothing is sent to a server that doesn't offer it. A password is never sent over an unencrypted connection.
- **Three settings are secrets:** the password, the webhook's secret, and the webhook's address, as many addresses contain a key. You can put each of them in the configuration as `smtp_password`, `webhook_url` and `webhook_secret`, in a file of its own as above, or in the environment as `SENNIT_ALERTS_SMTP_PASSWORD`, `SENNIT_ALERTS_WEBHOOK_URL` and `SENNIT_ALERTS_WEBHOOK_SECRET`. They are never logged or shown.

### What there is an alert for

| Kind | When | After | Level |
| --- | --- | --- | --- |
| `master` | A master can't be reached, or no longer takes part | 2 min. | bad |
| `server` | A chunk server is down | 2 min. | bad |
| `disk` | A disk is broken or missing, on a server that is up | 2 min. | bad |
| `lost` | Chunks in use have no copy anywhere | immediately | bad |
| `copies` | Chunks have too few copies | 30 min. | bad |
| `damaged` | Damaged copies were found. Shown for a day. Bad if there is no good copy | immediately | warn or bad |
| `stuck` | Files can't be used until a chunk server is back | 5 min. | bad |
| `full` | Something can't be written, as [too few servers have space](servers-and-disks.md#when-it-is-full) or the masters' disks are full | 2 min. | bad |
| `diskfull` | A disk is 90% full. Bad from 97% | 10 min. | warn or bad |
| `masterfull` | A master's disk has less than 512 MiB left. Bad below 256 MiB | 10 min. | warn or bad |
| `space` | All disks together are 85% full. Bad from 95% | 10 min. | warn or bad |
| `quota` | A bucket has used 90% of its quota. Bad when it has used all of it | 10 min. | warn or bad |
| `snapshot` | A scheduled snapshot wasn't created | 15 min. | warn |
| `clock` | A machine's clock differs by more than 5 s from the active master's | 5 min. | warn |
| `version` | Masters and chunk servers have different versions | 1 hour | warn |
| `sending` | Messages can't be sent. The other way of sending, `status` and the web UI show this | 30 min. | warn |

`sennit status` and the web UI's overview also show these alerts, even without `[alerts]`.

### When a message comes

- **You get one message when a problem starts and one when it is over.** Problems that start within 30 seconds of each other are in one message.
- **A problem is over once it has been gone for 5 minutes.** If it comes back within an hour of that, it must be gone for 10 minutes the next time, then 20, up to an hour. So a problem that comes and goes is one alert and not a hundred.
- **If a warning gets worse,** you get another message. If a problem gets less serious, you don't.
- **Problems that continue** are listed in every message. If there was no message for a day, you get a reminder.
- **If another master takes over,** it knows which messages were sent and doesn't repeat them. The active master shares that list with the others after each change. If it dies after sending a message but before sharing the list, you get that message twice. The list isn't in the log that a majority of masters writes, because an older master wouldn't know that kind of entry during an upgrade, and a repeated message does no harm.
- **If a message can't be sent,** the master tries again after 10 seconds, then waits longer each time, up to 15 minutes. The message that is finally sent describes the situation at that time. Nothing else waits for it.

### The webhook

The webhook is a `POST` with JSON. Any answer from 200 to 299 counts as success, and redirects aren't followed.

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

- Chat services that accept a message with a `text`, such as Slack or Mattermost, can show it without changes.
- Entries in `over` also have `until`. The `key` of a problem stays the same from its start to its end.
- **With a secret**, the request has two more headers. `X-SennitFS-Time` has Unix seconds, and `X-SennitFS-Signature` has `sha256=` followed by the HMAC-SHA256, in hex, of that time, a dot and the body. Refuse a time that is more than a few minutes off, so that nobody can send an old message again:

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
| 3 | Unknown: no configuration, no key, or another version |

It finds the same problems as the alerts, with the same limits, but reports them immediately: your monitoring system decides how often a problem must be seen before it alerts. It waits 15 seconds for an answer, or as long as you set with `--timeout`. Like any command, it needs the masters and a [key](keys.md), which must be allowed to read the status.

```
define command {
    command_name  check_sennitfs
    command_line  /usr/local/bin/sennit status --check --config /etc/sennitfs/admin.toml
}
```

## Metrics and health checks

These are off unless you add this section. It works in every process of `sennit run`, whatever its roles:

```toml
[metrics]
listen = "10.0.0.1:7790"
token_file = "/etc/sennitfs/metrics-token"   # or SENNIT_METRICS_TOKEN
# tls = true   # HTTPS, or tls_cert and tls_key: see s3.md
```

**You need a token unless only this machine can reach the `listen` address**, such as `127.0.0.1:7790`. Without a token SennitFS refuses to start, because metrics have the names of servers, disks and buckets and how much is in them, which not everybody on a network should see. `open = true` allows anyone who can reach the address to read the metrics without a token. Without [HTTPS](s3.md#https) the token crosses the network unencrypted.

| Path | Token | |
| --- | --- | --- |
| `/metrics` | yes | For Prometheus, in its text format |
| `/livez` | no | 200, or 503 if this process must be restarted because its master gave up |
| `/readyz` | no | 200 if this process can do its work, or 503 with the reason: it is starting, it doesn't know an active master, or none of its disks works |

Use only `/livez` to decide on a restart. A process that isn't ready is usually waiting for others, and restarting it makes that take longer.

```yaml
scrape_configs:
  - job_name: sennitfs
    authorization:
      credentials_file: /etc/prometheus/sennitfs-token
    static_configs:
      - targets: ["10.0.0.1:7790", "10.0.0.2:7790", "10.0.0.3:7790"]
```

A scrape costs the masters nothing. It shows what the active master saw at its last check, at most about 10 seconds ago, and numbers that the processes count anyway.

### The cluster

Only the active master has these metrics, so each appears once. After another master takes over, they come from its process. So ignore `instance` in queries, as in `max without (instance) (...)`.

| `sennit_cluster_` | |
| --- | --- |
| `seen_timestamp_seconds` | When the active master last checked |
| `master_up`, `master_behind_entries` `{master}` | |
| `server_up`, `server_draining` `{server}` | |
| `server_bytes_total`, `server_operations_total` `{server,what}` | Read, written and copied |
| `disk_up`, `disk_size_bytes`, `disk_free_bytes`, `disk_used_bytes`, `disk_chunks` `{server,disk}` | |
| `checked_timestamp_seconds`, `chunks` | The last full check of all chunks |
| `chunks_in_state` `{state}` | `under` and `over` for too few and too many copies, `lost`, `misplaced`, `unused`, `archived` |
| `chunks_waiting`, `chunks_repairing`, `copies_total` `{what}` | Copies made, removed, placed, damaged. Starts from 0 whenever a master becomes active |
| `balance_left_bytes`, `drain_left_chunks` `{server,disk}` | What is left to move |
| `files_locked`, `files_stuck` | |
| `buckets` | Number of buckets |
| `bucket_size_bytes`, `bucket_files`, `bucket_quota_bytes` `{bucket}` | For at most 200 buckets: those with a quota first, then the largest |
| `alerts` `{kind,level}` | The current [alerts](#what-there-is-an-alert-for) |

### Each process

| | |
| --- | --- |
| `sennit_build_info` `{version,goversion}`, `sennit_role` `{role}` | Always 1 |
| `sennit_master_active`, `sennit_master_epoch`, `sennit_master_last_entry`, `sennit_master_applied_entry` | A master |
| `sennit_master_requests_total` `{what}` | Requests it answered as the active master |
| `sennit_chunks_bytes_total`, `sennit_chunks_operations_total` `{what}` | A chunk server |
| `sennit_http_requests_total` `{server,method,code}`, `sennit_http_request_seconds` (a histogram), `sennit_http_requests_in_flight`, `sennit_http_received_bytes_total`, `sennit_http_sent_bytes_total` | S3 (`server="s3"`) and the web UI (`"ui"`) |
| `sennit_operations_total`, `sennit_operation_seconds_total` `{op}` | Operations this process requested from masters and chunk servers. Divide seconds by operations to see how long one takes |
| `sennit_upload_memory_bytes` `{role}` | Memory used by uploads through S3 and the web UI, out of the 128 MiB they share. When all of it is in use, uploads continue in smaller steps |
| `go_goroutines`, `go_memstats_*`, `go_gc_cycles_total`, `process_start_time_seconds`, `process_cpu_seconds_total` | |

There are no separate metrics for NFS requests, and none for mounts, which are processes of their own.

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

The first rule covers what alerts from the cluster itself can't tell you.
