<h1 align="center">Deferra</h1>

<p align="center">
  <b>Delayed and scheduled HTTP webhooks for your own server.</b><br>
  A tiny, self-hosted "wake me up later" service: your app hands over a request, Deferra fires it at the right time.
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white">
  <img alt="Platform" src="https://img.shields.io/badge/platform-linux%20amd64%20%7C%20arm64-lightgrey">
  <img alt="Storage" src="https://img.shields.io/badge/storage-embedded%20(bbolt)-blue">
  <img alt="Version" src="https://img.shields.io/badge/version-1.0.0-green">
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache%202.0-blue"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#http-api">HTTP API</a> ·
  <a href="#cli">CLI</a> ·
  <a href="#configuration">Configuration</a> ·
  <a href="#security-model">Security</a> ·
  <a href="README.ru.md">Документация на русском</a>
</p>

---

## Why

Applications constantly need to *do something later*: expire an unpaid order in 30 minutes, remind a user one hour before a meeting, retry a failed sync tomorrow morning, ping a report endpoint every weekday at 09:00.

The usual answers are heavy (a message broker with delayed-message plugins, a job framework tied to one language) or fragile (`sleep` in a worker, rows in a table polled by cron every minute).

Deferra is a single static binary that does one thing well:

```text
"At 2026-12-21 10:00 +05:00, send POST https://shop.example/orders/42/expire with {"order":42}."
```

It stores that intent durably, fires it on time, retries on network failures, signs the request, and keeps an audit trail of every attempt. Any language that can make an HTTP call can use it.

## Features

- **One-off, delayed and recurring jobs** — exact time (`run_at`), relative delay (`delay: "10m"`) or cron (`"0 9 * * MON-FRI"`) with per-job time zones.
- **Durable** — every job is committed to an embedded B+tree database (bbolt, fsync'd) before the API answers. Survives restarts, crashes and reinstalls.
- **Retries with exponential backoff** on connection errors and timeouts; optionally on `5xx`.
- **Signed requests** — `X-Deferra-Signature: sha256=HMAC(secret, timestamp.payload)` so receivers can verify origin and reject replays.
- **Idempotency keys** — send the same `key` twice and you get the same job back.
- **Full control by ID** — get status and attempt history, edit, reschedule, cancel, run now.
- **Local-only by design** — binds to loopback, rejects non-loopback peers, requires a bearer token.
- **SSRF guard** — optional block of private / loopback targets, enforced *after* DNS resolution.
- **Operations-friendly** — systemd unit with sandboxing, structured logs to journald, one-command install and safe in-place upgrades with automatic DB backups.
- **Zero runtime dependencies** — one ~8 MB static binary, no database server, no JVM, no Erlang.

## How it works

### Architecture

```mermaid
flowchart LR
    subgraph host["Your server"]
        direction LR
        app["Your app<br/>PHP / Node / Python / cron script"]
        cli["deferra CLI"]

        subgraph deferra["deferra serve (systemd: deferra.service)"]
            direction TB
            api["HTTP API<br/>127.0.0.1:7979<br/>loopback + bearer token"]
            sched["Scheduler<br/>min-heap of next run times"]
            pool["Worker pool<br/>N concurrent deliveries"]
            db[("jobs.db<br/>bbolt, fsync")]
            api -- "validate + persist" --> db
            api -- "plan" --> sched
            sched -- "due job" --> pool
            pool -- "claim / result / history" --> db
            pool -- "retry or next cron run" --> sched
        end

        app -- "POST /v1/jobs" --> api
        cli -- "list / get / edit / cancel" --> api
    end

    pool -- "GET / POST / PUT / PATCH / DELETE<br/>+ X-Deferra-Signature" --> target["Target URL<br/>your endpoint or a 3rd-party webhook"]
```

- **API** validates the request, normalises the time to UTC, writes the job to disk and only then replies `201`.
- **Scheduler** keeps an in-memory min-heap of `(run_at, job_id, version)`. A single timer sleeps until the earliest entry. Edits and cancels bump the job version, so stale heap entries are discarded lazily — no heap surgery, no locks held during I/O.
- **Workers** atomically *claim* a job (`scheduled → running`, attempt+1) in a DB transaction, perform the HTTP call, then write the result. If the job was cancelled mid-flight, the cancel wins.
- **On startup** Deferra rebuilds the heap from disk. Jobs left in `running` by a crash are re-queued (at-least-once delivery). Jobs whose time passed while the service was down run immediately (or are skipped, see `missed_policy`).

### Job lifecycle

```mermaid
stateDiagram-v2
    direction LR
    [*] --> scheduled: create
    scheduled --> running: run_at reached
    running --> done: target answered
    running --> retrying: error / timeout
    retrying --> running: after backoff
    running --> failed: no attempts left
    running --> scheduled: cron, next run
    scheduled --> cancelled: cancel
    retrying --> cancelled: cancel
    done --> [*]
    failed --> [*]
    cancelled --> [*]
```

- `error / timeout` also includes `5xx` answers when `retry_on_5xx` is on.
- `POST /v1/jobs/{id}/run` moves any job, including a finished one, back to `scheduled` with `run_at = now`.
- Finished jobs (`done`, `failed`, `cancelled`) are purged after `retention` (7 days by default).

"Done" means *the target answered with an HTTP response*. Deferra does not interpret the body; it records the status code and the first bytes of the response in the job history.

### A delivery, step by step

```mermaid
sequenceDiagram
    autonumber
    participant App as Your app
    participant D as Deferra
    participant DB as jobs.db
    participant T as Target URL

    App->>D: POST /v1/jobs (url, method, run_at, payload)
    D->>DB: persist job (status=scheduled)
    D-->>App: 201 Created, job id dfr_01J...
    Note over D: ...waits until run_at...
    D->>DB: claim (running, attempt=1)
    D->>T: POST payload + X-Deferra-* headers
    alt network error or timeout
        T--xD: connection refused
        D->>DB: retrying, run_at = now + backoff
        Note over D: 30s, 1m, 2m, 4m ... capped at 1h
        D->>T: attempt 2
    end
    T-->>D: 200 OK
    D->>DB: done, history += {code, duration, response}
    App->>D: GET /v1/jobs/dfr_01J...
    D-->>App: status done + attempt history
```

## Quick start

```bash
git clone https://github.com/A01L/Deferra.git
cd Deferra
sudo ./install.sh
```

The installer prints the API address and a generated token. Schedule your first job:

```bash
TOKEN=$(sudo deferra token)

curl -s http://127.0.0.1:7979/v1/jobs \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
        "url": "https://httpbin.org/post",
        "delay": "1m",
        "payload": {"hello": "world"}
      }'
```

```json
{"duplicate":false,"job":{"id":"dfr_01MAAP23K65T02HJRHR31YV2DQ","url":"https://httpbin.org/post","method":"POST","payload":{"hello":"world"},"run_at":"2026-12-20T21:35:58Z","status":"scheduled","attempt":0,"max_attempts":5, "...": "..."}}
```

Watch it fire:

```bash
deferra list
deferra get dfr_01MAAP23K65T02HJRHR31YV2DQ
```

## Installation

Requirements: Linux (tested on Ubuntu 22.04 / 24.04) with systemd, `amd64` or `arm64`.

```bash
sudo ./install.sh            # interactive
sudo ./install.sh --yes      # non-interactive (CI, Ansible, cloud-init)
sudo ./install.sh --port 8090
```

What the installer does:

| Step | Detail |
|---|---|
| Build | Uses local Go ≥ 1.22 with the vendored modules (offline). No Go? Uses the prebuilt `dist/deferra-linux-<arch>`. Neither? Downloads a temporary Go toolchain, builds, deletes it. |
| User & dirs | System user `deferra`; `/etc/deferra` (0750 root:deferra), `/var/lib/deferra` (0750 deferra). |
| Config | Writes `/etc/deferra/deferra.conf` with a random 192-bit API token and a 256-bit signing secret. |
| Service | Installs a sandboxed systemd unit, enables it, waits for `/health`. |

### Upgrading and reinstalling

Pull the new version and run the same script:

```bash
git pull && sudo ./install.sh
```

When Deferra is already installed, the installer shows the installed and new versions plus the number of pending jobs, and asks:

```text
  1) Reinstall / update — keep scheduled jobs and settings  (recommended)
  2) Clean install — DELETE all jobs and settings, start from zero
  3) Cancel
```

Option **1** (the default, also used by `--yes`):

1. stops the service gracefully — in-flight deliveries are allowed to finish;
2. copies `jobs.db` to `/var/lib/deferra/backups/jobs-YYYYMMDD-HHMMSS.db` (last 5 kept);
3. atomically replaces the binary and refreshes the unit;
4. starts the service and health-checks it.

Your jobs, token and settings are untouched. Jobs that came due during the short downtime fire right after start.

Option **2** requires typing `DELETE` and still takes a backup first.

### Uninstalling

```bash
sudo ./uninstall.sh          # remove service + binary, keep jobs and config
sudo ./uninstall.sh --purge  # remove everything (asks for confirmation)
```

### Files

| Path | Purpose |
|---|---|
| `/usr/local/bin/deferra` | Server and CLI (same binary) |
| `/etc/deferra/deferra.conf` | Configuration |
| `/var/lib/deferra/jobs.db` | Job store |
| `/var/lib/deferra/backups/` | DB snapshots taken by the installer |
| `/etc/systemd/system/deferra.service` | Unit file |

## HTTP API

Base URL `http://127.0.0.1:7979`. Every endpoint except `/health` requires:

```http
Authorization: Bearer <token>
```

(`X-Deferra-Token: <token>` is accepted too.) Requests from non-loopback addresses get `403`.

### Endpoints

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/jobs` | Create a job |
| `GET` | `/v1/jobs` | List jobs (`status`, `tag`, `limit`, `offset`, `order=asc`, `full=1`) |
| `GET` | `/v1/jobs/{id}` | Job with attempt history |
| `PATCH` | `/v1/jobs/{id}` | Edit a pending job (partial update) |
| `DELETE` | `/v1/jobs/{id}` | Cancel |
| `POST` | `/v1/jobs/{id}/run` | Run now (also re-runs a finished job) |
| `GET` | `/v1/stats` | Version, uptime, counters, job counts by status |
| `GET` | `/health` | Liveness probe (no auth) |

### Create a job

```http
POST /v1/jobs
Content-Type: application/json

{
  "url": "https://shop.example/orders/42/expire",
  "method": "POST",
  "run_at": "2026-12-21T10:00:00+05:00",
  "payload": {"order": 42, "reason": "unpaid"},
  "headers": {"X-Api-Key": "s3cr3t"},
  "key": "order-42-expire",
  "name": "Expire unpaid order 42",
  "tags": ["shop", "orders"],
  "timeout": "15s",
  "max_attempts": 5,
  "retry_on_5xx": true
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `url` | string | yes | `http://` or `https://`, no credentials in the URL |
| `run_at` | string \| number | one of three | RFC 3339 (`2026-12-21T10:00:00+05:00`), local `"2026-12-21 10:00"` (in `timezone`), or Unix seconds/ms |
| `delay` | string | one of three | `"30s"`, `"10m"`, `"2h"`, `"1d"` |
| `cron` | string | one of three | 5-field cron, names (`MON-FRI`, `JAN`), steps, lists, `@hourly`/`@daily`/`@weekly`/`@monthly`/`@yearly` |
| `timezone` | string | no | IANA zone for `cron` and offset-less `run_at`; defaults to the server setting |
| `until` | string \| number | no | Stop a cron job after this time |
| `method` | string | no | `GET`, `POST` (default), `PUT`, `PATCH`, `DELETE`, `HEAD`. Aliases: `UPDATE` → `PATCH`, `JSON` → `POST` |
| `payload` / `body` | any JSON | no | Up to `max_payload_bytes` |
| `headers` | object | no | Extra request headers (`Host` and `Content-Length` are reserved) |
| `timeout` | string \| number | no | 1s – 10m, default `request_timeout` |
| `max_attempts` | int | no | 1 – 100, default `max_attempts` (1 = no retries) |
| `retry_on_5xx` | bool | no | Treat 5xx as a failure worth retrying |
| `key` | string | no | Idempotency key. Same key → existing job, `200` and `"duplicate": true` |
| `name`, `tags` | string, string[] | no | For humans and filtering |

Response `201 Created`:

```json
{
  "duplicate": false,
  "job": {
    "id": "dfr_01MAANSD88SPZ42FV69ETJ4D4N",
    "key": "order-42-expire",
    "url": "https://shop.example/orders/42/expire",
    "method": "POST",
    "payload": {"order": 42, "reason": "unpaid"},
    "run_at": "2026-12-21T05:00:00Z",
    "timeout": "15s",
    "max_attempts": 5,
    "retry_on_5xx": true,
    "status": "scheduled",
    "attempt": 0,
    "runs": 0,
    "created_at": "2026-12-20T21:30:10Z",
    "version": 1
  }
}
```

Times in responses are always UTC. IDs are ULID-based (`dfr_` + 26 chars), so they sort by creation time.

### Edit, cancel, run now

```bash
# move it
curl -X PATCH  $API/v1/jobs/$ID -H "$AUTH" -d '{"run_at":"2026-12-25 12:00"}'
# change target and payload
curl -X PATCH  $API/v1/jobs/$ID -H "$AUTH" -d '{"url":"https://new.example/hook","payload":{"v":2}}'
# turn a cron job into a one-off / change its schedule
curl -X PATCH  $API/v1/jobs/$ID -H "$AUTH" -d '{"cron":"*/15 * * * *"}'
# cancel
curl -X DELETE $API/v1/jobs/$ID -H "$AUTH"
# fire immediately
curl -X POST   $API/v1/jobs/$ID/run -H "$AUTH"
```

Only `scheduled` / `retrying` jobs can be edited; otherwise the API answers `409 Conflict`.

### Errors

```json
{"error": "cannot parse time \"tomorrow\" (use RFC3339 like 2026-12-21T10:00:00+05:00, ...)"}
```

| Code | Meaning |
|---|---|
| `400` | Invalid input (bad URL, time, cron, method, JSON) |
| `401` | Missing or wrong token |
| `403` | Caller is not on localhost |
| `404` | No such job |
| `409` | Job state does not allow the operation |

## Delivery semantics

### What the target receives

| Method | Payload goes to |
|---|---|
| `POST`, `PUT`, `PATCH`, `DELETE` | Request body, `Content-Type: application/json; charset=utf-8` |
| `GET`, `HEAD` | Query string: `{"q":"x y","n":5,"ids":[1,2]}` → `?q=x+y&n=5&ids=1&ids=2` (nested objects are JSON-encoded) |

Headers added to every request:

| Header | Example | Meaning |
|---|---|---|
| `X-Deferra-Job-Id` | `dfr_01MAANSD88SPZ42FV69ETJ4D4N` | Stable job ID — use it to de-duplicate |
| `X-Deferra-Attempt` | `2` | Attempt number within the current run |
| `X-Deferra-Run` | `14` | Run number (cron jobs) |
| `X-Deferra-Timestamp` | `1797802212` | Unix time the request was signed |
| `X-Deferra-Signature` | `sha256=5ddb1f45…` | HMAC-SHA256 over `timestamp + "." + payload` |
| `X-Deferra-Key` | `order-42-expire` | Idempotency key, if set |
| `User-Agent` | `Deferra/1.0.0` | |

Redirects are followed (up to 5).

### Retries

A run fails when the connection cannot be made, the request times out, or (with `retry_on_5xx`) the target answers `500–599`. The next attempt is scheduled with exponential backoff:

```text
delay(n) = min(retry_backoff * 2^(n-1), retry_max_backoff)

defaults: 30s → 1m → 2m → 4m → (failed after 5 attempts)
```

Any other response (`2xx`, `3xx` after redirects, `4xx`, and `5xx` unless enabled) completes the run: the target *was reached*.

### Guarantees

- **At-least-once.** If the process dies after the request left but before the result was saved, the job is sent again on restart. Make handlers idempotent using `X-Deferra-Job-Id` (or your own `key`).
- **Durability.** A `201` means the job is on disk (bbolt commits with fsync).
- **Timing.** Jobs fire within milliseconds of `run_at` while the service is running. Missed jobs follow `missed_policy`.
- **Ordering.** Jobs with the same `run_at` may run in parallel; there is no ordering guarantee between jobs.

### Verifying signatures

PHP:

```php
$ts  = $_SERVER['HTTP_X_DEFERRA_TIMESTAMP'] ?? '';
$sig = $_SERVER['HTTP_X_DEFERRA_SIGNATURE'] ?? '';
$raw = file_get_contents('php://input');

$expected = 'sha256=' . hash_hmac('sha256', $ts . '.' . $raw, $secret);
if (!hash_equals($expected, $sig) || abs(time() - (int)$ts) > 300) {
    http_response_code(401);
    exit;
}
```

Node.js:

```js
import crypto from "node:crypto";

function verify(secret, ts, rawBody, signature) {
  const expected = "sha256=" + crypto.createHmac("sha256", secret).update(`${ts}.${rawBody}`).digest("hex");
  return Math.abs(Date.now() / 1000 - Number(ts)) < 300 &&
         crypto.timingSafeEqual(Buffer.from(expected), Buffer.from(signature));
}
```

For `GET` jobs the signature covers the original JSON payload, not the query string.

## CLI

The same binary is the CLI. It reads `/etc/deferra/deferra.conf` for the address and token, so run it with `sudo` or add yourself to the `deferra` group (`sudo usermod -aG deferra $USER`).

```text
$ deferra status
Service:         deferra (systemd: active, enabled)
CLI version:     1.0.0
Config:          /etc/deferra/deferra.conf
API:             UP  http://127.0.0.1:7979  (port 7979, localhost only)
Server version:  1.0.0  pid 9844
Uptime:          3d4h
Timezone:        Asia/Almaty
Data:            /var/lib/deferra (128.0 KB)
Workers:         16
Jobs pending:    3 (scheduled 3, retrying 0, running 0)
Jobs finished:   done 412, failed 2, cancelled 9 (kept 7d)
Since start:     418 delivered, 7 errors
```

```text
$ deferra list --status pending
ID                              STATUS     METHOD  RUN AT               TRY  CRON         URL                            NAME
dfr_01MAANYJT597YBG4NKEEEMZNBR  scheduled  POST    2026-12-21 09:00:00  0/5  0 9 * * *    https://example.com/report     daily-report
dfr_01MAANYJSXMF5H3JW0DKVM61J5  scheduled  POST    2027-01-05 09:00:00  0/5  -            https://example.com/invoice    invoice-1
Shown 2 of 2.
```

```text
$ deferra get dfr_01MAANSD8P16P0WM4GPZ7JDTME
ID:           dfr_01MAANSD8P16P0WM4GPZ7JDTME
Status:       FAILED
Target:       POST http://127.0.0.1:9919/down
Attempts:     3 of 3 (timeout 30s, retry on 5xx: false)
Last result:  dial tcp 127.0.0.1:9919: connect: connection refused

History:
  #  STARTED              MS  RESULT                                                RESPONSE
  1  2026-12-21 02:30:11  0   dial tcp 127.0.0.1:9919: connect: connection refused
  2  2026-12-21 02:30:12  0   dial tcp 127.0.0.1:9919: connect: connection refused
  3  2026-12-21 02:30:14  0   dial tcp 127.0.0.1:9919: connect: connection refused
```

| Command | Description |
|---|---|
| `deferra status` | Service state, port, uptime, job counts |
| `deferra ports` | Listening address and port |
| `deferra start \| stop \| restart` | systemd control |
| `deferra logs [-n 100] [-f]` | journald logs |
| `deferra config` / `check` / `token` / `version` | Inspect configuration |
| `deferra count [--status S]` | Job counts |
| `deferra list [--status S] [--tag T] [--limit N] [--all] [--json]` | List jobs |
| `deferra get <id>` (alias `status <id>`) | Job details and history |
| `deferra add --url U (--at T \| --in D \| --cron E) [--data JSON]` | Create |
| `deferra edit <id> [--at T] [--url U] [--data JSON] ...` | Partial update |
| `deferra cancel <id>...` | Cancel one or more |
| `deferra run <id>...` | Run now |

Run `deferra --help` for every flag.

## Examples

### PHP

A dependency-free client lives in [`examples/php/Deferra.php`](examples/php/Deferra.php):

```php
require 'Deferra.php';

$d = new Deferra('http://127.0.0.1:7979', getenv('DEFERRA_TOKEN'));

// expire an unpaid order in 30 minutes, safely re-callable
$job = $d->schedule(
    'https://shop.example/orders/42/expire',
    '+30 minutes',
    ['order' => 42],
    ['key' => 'order-42-expire', 'retry_on_5xx' => true]
);

// remind a user an hour before the meeting (GET with query params)
$d->schedule('https://bot.example/remind', $meetingAt->modify('-1 hour'),
    ['user' => 15, 'text' => 'Meeting in 1 hour'], ['method' => 'GET']);

// every weekday at 09:00 Almaty time
$d->cron('https://crm.example/reports/daily', '0 9 * * MON-FRI', null,
    ['timezone' => 'Asia/Almaty']);

$d->reschedule($job['id'], '+1 hour');   // customer asked for more time
$d->cancel($job['id']);                  // customer paid
```

### Shell

```bash
deferra add --url https://example.com/hook --in 10m --data '{"order":42}' --name "order 42"
deferra add --url https://example.com/report --method GET --cron "0 9 * * MON-FRI" --tz Asia/Almaty
deferra edit dfr_01MAANSD9WERBRZEAFPQRV1SFR --at "2026-12-25 12:00"
deferra cancel dfr_01MAANSD9WERBRZEAFPQRV1SFR
```

More in [`examples/curl.sh`](examples/curl.sh) and the signature-checking receiver [`examples/php/receiver.php`](examples/php/receiver.php).

## Configuration

`/etc/deferra/deferra.conf`, `key = value`. Apply changes with `sudo deferra restart`. Durations accept `s`, `m`, `h`, `d`.

| Key | Default | Description |
|---|---|---|
| `listen` | `127.0.0.1:7979` | API address; must be a loopback address |
| `token` | generated | Bearer token; empty disables auth (not recommended) |
| `signing_secret` | generated | HMAC secret; empty disables signing |
| `data_dir` | `/var/lib/deferra` | Where `jobs.db` lives |
| `timezone` | server zone | Default zone for cron and offset-less times |
| `workers` | `16` | Concurrent deliveries |
| `request_timeout` | `30s` | Default per-request timeout |
| `max_attempts` | `5` | Default attempts per run |
| `retry_backoff` | `30s` | First retry delay (doubles each time) |
| `retry_max_backoff` | `1h` | Backoff cap |
| `retry_on_5xx` | `false` | Default for jobs that don't set it |
| `allow_private_targets` | `true` | Allow loopback / RFC 1918 / link-local targets |
| `missed_policy` | `run` | `run` = fire overdue jobs on start; `skip` = drop them (cron jumps to next occurrence) |
| `retention` | `7d` | Keep finished jobs this long |
| `max_payload_bytes` | `1048576` | Payload size limit |
| `max_response_bytes` | `2048` | Response bytes kept in history |
| `log_level` | `info` | `info` or `debug` |

## Security model

Deferra assumes **the processes on the same host are the only clients**.

| Layer | Control |
|---|---|
| Network | Listener must be a loopback address (enforced at config load); every request's peer address is checked again. |
| Authentication | Constant-time bearer-token comparison on every endpoint except `/health`. |
| Secrets at rest | Config is `0640 root:deferra`; the CLI needs `sudo` or group membership to read the token. |
| Outbound integrity | HMAC-SHA256 signature + timestamp on every request. |
| SSRF | With `allow_private_targets = false`, private, loopback, link-local and CGNAT targets are rejected at validation **and** at dial time, after DNS resolution (defeats DNS rebinding). Enable this if job URLs can be influenced by end users. |
| Process | Runs as an unprivileged `deferra` user under systemd with `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`, `PrivateDevices`, an empty capability set and write access only to `data_dir`. |
| Input limits | Payload size cap, header size cap, server read/write timeouts. |

## Operations

- **Logs:** `deferra logs -f` — one structured line per delivery (`id`, `method`, `url`, `attempt`, `code`, `ms`, `err`, `status`).
- **Monitoring:** poll `GET /v1/stats` (`pending`, `jobs.failed`, `errors`) or `GET /health`.
- **Backups:** the installer snapshots `jobs.db` on every upgrade. For scheduled backups, copy the file while the service is stopped, or use `bbolt`'s hot-backup tooling.
- **Capacity:** the scheduler keeps only `(time, id, version)` per pending job in memory; hundreds of thousands of pending jobs fit in a few tens of MB. Listing scans the store, so prefer `status`/`tag` filters and pagination on very large sets.

## Deferra vs. alternatives

| | Deferra | Redis (sorted sets / keyspace events) | RabbitMQ (delayed-message plugin) | System cron |
|---|---|---|---|---|
| Dynamic, per-item schedule from code | ✔ | build it yourself | ✔ | ✘ |
| Durable across restarts | ✔ | depends on persistence settings | ✔ | n/a |
| Calls HTTP for you, with retries | ✔ | ✘ | ✘ (needs consumers) | ✘ |
| Cancel / edit by ID | ✔ | manual | ✘ | ✘ |
| Footprint | 1 binary, ~10 MB RAM | server | Erlang VM + plugin | built-in |

Deferra is not a message broker. It does not fan out, queue work for consumers, or guarantee ordering. It is the missing piece between "my app knows *when*" and "something must call *this URL* at that moment".

## Project layout

```text
cmd/deferra/          entry point (server + CLI)
internal/api/         HTTP API, auth, loopback guard
internal/scheduler/   heap scheduler, worker pool, HTTP delivery, signing
internal/store/       bbolt persistence, idempotency index, retention purge
internal/job/         job model, validation, time and method parsing, SSRF checks
internal/cron/        5-field cron parser
internal/config/      config file loader
internal/ids/         ULID-style IDs
internal/cli/         command-line interface
examples/             curl and PHP client / receiver
dist/                 prebuilt Linux binaries used by install.sh
vendor/               vendored Go modules (offline builds)
install.sh, uninstall.sh
```

## Development

```bash
make build     # bin/deferra
make test      # unit + integration tests
make dist      # dist/deferra-linux-{amd64,arm64}

# run locally without installing
cat > dev.conf <<'CONF'
listen = 127.0.0.1:7979
token = dev
data_dir = ./data
CONF
go run ./cmd/deferra serve --config dev.conf
DEFERRA_CONFIG=dev.conf go run ./cmd/deferra list
```

Release checklist: bump `VERSION`, update `CHANGELOG.md`, run `make test dist`, commit, tag `vX.Y.Z`.

## Roadmap

- Prometheus `/metrics` endpoint
- Per-job delivery callbacks (notify your app when a job finishes)
- Unix-socket listener
- Optional PostgreSQL backend for multi-node deployments

## License

Deferra is licensed under the [Apache License, Version 2.0](LICENSE). You may use it in commercial and closed-source products, modify and redistribute it; keep the license and the [NOTICE](NOTICE) file with copies you distribute.

Copyright 2026 Nuradil Takhirov.
