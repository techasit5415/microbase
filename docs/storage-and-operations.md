# Storage, Caching, Logs, Rate Limits, Mail & Operations

## File Storage (Local Disk & Hot-Swappable S3)

- **Upload**: `POST /api/files` (`multipart/form-data` with field `file`, max 20 MB, **requires `Authorization: Bearer <token>`**).
- **File Token**: `POST /api/files/token` (**requires `Authorization: Bearer <token>`**) mints a 2-minute session-bound `?token=` for protected downloads (automatically invalidated if the user's `token_key` rotates or account is deleted).
- **Download**: `GET /api/files/:filename` or `GET /api/files/:collection/:recordId/:filename` (requires Bearer auth or `?token=`; automatically enforces the owning record's `view` API rule to prevent cross-user BOLA downloads).
- **On-the-fly Image Thumbnails**: Append `?thumb=WxH` (e.g. `?thumb=100x100` or `?thumb=480x0`) using preset dimensions (`32..1024`) for JPEG/PNG resizing.

### Connecting S3 / Cloudflare R2 / MinIO

Open **Settings → Files storage** (`/_/settings/storage`, `PUT /api/settings/s3`):
- Toggle **Enabled**, fill **Endpoint URL**, **Bucket**, **Region** (`auto` for Cloudflare R2), **Access Key**, and **Secret Key**.
- Enable **Force path-style addressing** for MinIO or Cloudflare R2.
- Microbase validates bucket access via AWS SigV4 `HEAD Bucket` and hot-swaps storage immediately without restarting.

---

## Hot-Swappable Redis Cache

By default, Microbase uses an in-memory cache (`memory`) for schema caching, rate limiting, OAuth states, and OTPs.
To scale horizontally, open **Settings → Database & Cache** (`/_/settings/database`, `PUT /api/settings/redis`) and set `redis://host:6379/0`. Microbase verifies `PING` and hot-swaps the cache live. `GET /api/settings/redis` masks any embedded Redis password as `REDACTED` (and returns `has_password: true`); existing credentials for Redis, PostgreSQL, SMTP, and S3 are only reused when the target host/endpoint is unchanged. When `ENCRYPTION_KEY` is configured in `microbase.conf` (or OS env), all stored secrets (SMTP password, S3 `secret_key`, Redis URL, OAuth `client_secret`/`profile_api_key`, and Webhook `auth_token`/`secret`) are encrypted at rest in PostgreSQL using **AES-256-GCM** (`enc:v1:...`).

---

## Persistent Logs & Logs Settings

HTTP request logs are persisted asynchronously to PostgreSQL `_logs` and viewed at `/_/logs` (`GET /api/logs`).

- **Automatic Noise Filtering**: Static Admin UI paths (`/_`, `/_/*`, `/favicon.ico`) and `/api/logs` itself are excluded from logging.
- **Auth Identity Tracking**: Authenticated API requests automatically record `auth` (`_superusers`, `users`, or custom auth collection), `auth_email`, and `auth_id`. Unauthenticated requests store empty `auth` (displayed as `—` / `N/A`).
- **Log Levels**:
  - `-4` (`DEBUG`)
  - `0` (`INFO` — HTTP 2xx/3xx)
  - `4` (`WARN` — HTTP 4xx)
  - `8` (`ERROR` — HTTP 5xx)
- **Server-Side Pagination & Search**: `GET /api/logs?page=1&per_page=30&search=WARN` searches across all persisted logs in PostgreSQL by level, method, URL, auth collection, email, IP, status, and user-agent.
- **Logs Settings (`GET/PUT /api/settings/logs`)**:
  - `max_days` (`0..365`): Set to `0` to delete all logs and disable logs persistence.
  - `min_level` (`-8..12`): Requests with level below `min_level` are ignored.
  - `max_bytes` (`0..1048576`): Per-field cap; `0` defaults to `~16KB` (`16384` bytes).
  - `log_ip` (`bool`): Toggle recording `remoteIP` and `userIP`.
  - `log_auth_id` (`bool`): Toggle recording `auth_id`.
- **Clear All Logs**: `DELETE /api/logs` (Admin only) or click the trash icon in the **Logs settings** modal.

---

## Live Rate Limiting

Configure per-path-prefix rate limits at **Settings → Application** (`/_/settings/application`, `GET/PUT /api/settings/ratelimits`):

```json
{
  "enabled": true,
  "rules": [
    { "label": "Login", "prefix": "/api/auth/login", "max_requests": 20, "duration_seconds": 60 },
    { "label": "Global API", "prefix": "/api/", "max_requests": 120, "duration_seconds": 60 }
  ]
}
```

- Toggle `enabled: false` live (for example, during load testing or bulk imports) without restarting the server.
- Changes persist to `_settings` (`rate_limit_rules`) and are reloaded automatically on startup.
- `/api/settings/ratelimits` is always exempt from rate limiting so superusers can never lock themselves out.
- **Anti-Spoofing IP Extraction**: Rate limiting and `SuperuserIPs` allowlists always use the direct peer socket IP (`RemoteAddr`) unless **Trusted Proxy** is explicitly enabled and the peer matches `trusted_cidrs` (or a private/loopback reverse proxy), parsing `X-Forwarded-For` right-to-left (`v0.14.0+`). Superuser login aliases (`/api/superusers/login`, `/api/collections/_superusers/auth-with-password`, `/api/admins/auth-with-password`) share one unified rate-limit bucket.
- **Memory & SSE Bounds**: In-memory cache automatically evicts expired keys every minute (100,000-key ceiling), and `/api/realtime` enforces a ceiling of 20 concurrent SSE connections per IP (1,000 global, returning `429 Too Many Requests`).

---

## Notification Hooks (Webhooks)

Configure outbound event hooks in **Settings → Webhooks** (`/_/settings/webhooks`, `POST /api/webhooks`) for `create`, `update`, `delete`, or `*` events:

- **Providers**:
  - **Discord Webhook**: Sends formatted rich Embeds with collection name, event, and record payload.
  - **Slack Webhook**: Sends Markdown-formatted messages to Slack Incoming Webhooks.
  - **Telegram Bot**: Sends HTML-formatted messages to `https://api.telegram.org/bot<TOKEN>/sendMessage?chat_id=<CHAT_ID>`.
  - **Firebase FCM (HTTP v1)**: Sends push notification payloads with `Authorization: Bearer <token>`.
  - **Generic HTTP**: POSTs JSON `{ "collection", "event", "record", "timestamp" }` with optional custom headers, HMAC-SHA256 signing secret, and configurable retry count (`max_retries`).
- **Filter Condition (`filter_expr`)**: Optional PocketBase-style condition (e.g. `status = "approved" && priority != "low"`) evaluated against the record before dispatching.
- **Custom Payload Template (`payload_template`)**: Optional JSON template with `{{collection}}`, `{{event}}`, `{{timestamp}}`, and `{{record.field}}` placeholders (JSON-escaped automatically).
- **Delivery History & Replay**:
  - `GET /api/webhooks/:id/logs` — Inspect the latest 50 delivery attempts (HTTP status, latency, request/response body; retained up to 100 per webhook).
  - `POST /api/webhooks/:id/logs/:logId/replay` — Re-send any previous delivery payload on demand.
- Use **Test** (`POST /api/webhooks/:id/test`) to verify delivery immediately.
- **SSRF Protection**: Outbound webhook and HTTP cron requests block loopback, private LAN, and link-local/metadata IP ranges (`127.0.0.0/8`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.169.254`) and disable automatic redirects by default. For trusted self-hosted LAN targets, opt in with `ALLOW_PRIVATE_WEBHOOKS=true`.

---

## SMTP Mail

Configure SMTP in **Settings → Mail settings** (`/_/settings/mail`, `PUT /api/settings/mail`) and verify delivery with **Send test** (`POST /api/settings/mail/test`). Used by email verification, password reset, email change, and 6-digit login OTP flows.

---

## Backups & Restore (`pg_dump` / `psql`)

Manage PostgreSQL SQL snapshots in **Settings → Backups** (`/_/settings/backups`):
- `POST /api/backups` — Create a timestamped `.sql` dump via `pg_dump` (credentials passed via `PG*` env vars, saved with `0600` permissions).
- `POST /api/backups/upload` — Upload an existing `.sql` backup file (saved with `0600` permissions).
- `GET /api/backups/:name` — Download backup file (requires `Authorization: Bearer <superuser_token>`).
- `POST /api/backups/:name/restore` — Validates the `.sql` dump (rejecting `psql` backslash meta-commands such as `\!`, `\i`, `\copy`, `\o`, `\connect` and SQL `COPY ... PROGRAM` statements), takes a temporary safety snapshot, resets the `public` schema, restores via `psql -X -v ON_ERROR_STOP=1` (passing credentials via `PG*` environment variables instead of CLI arguments), and flushes schema cache + reloads in-memory settings on success. If `psql` fails, the original database is automatically rolled back.
- `DELETE /api/backups/:name` — Remove backup file.

> **Prerequisites & `pgvector` Portability**:
> - `pg_dump` and `psql` must be available on `PATH` (or installed in standard PostgreSQL directories — auto-discovered on Windows, macOS, and Linux).
> - Microbase enables `pgvector` **lazily** (only when a collection defines a `vector` field), so backups from databases without vector fields do not include `CREATE EXTENSION vector`.
> - When restoring an older `.sql` backup that contains an unused `CREATE EXTENSION vector` statement onto a PostgreSQL server without `pgvector`, Microbase automatically strips the unused extension lines so restore succeeds.
> - If the backup actually contains `vector(...)` columns and the target PostgreSQL server lacks `pgvector`, restore aborts during pre-flight validation **without modifying the existing database**.

### Troubleshooting: `ERROR: extension "vector" is not available`

If your backup contains real `vector(...)` columns (or you are running an older Microbase release) and the target PostgreSQL server does not have `pgvector` installed, install `pgvector` on the target server:

- **Docker / Docker Compose**: Switch the PostgreSQL image from `postgres:<ver>` to `pgvector/pgvector:pg<ver>` (match your existing PostgreSQL major version, e.g. `pg16` or `pg17`):
  ```yaml
  services:
    postgres:
      image: pgvector/pgvector:pg17
  ```
  Then recreate the container (`docker compose up -d`) and run Restore again.

- **Ubuntu / Debian (VM, LXC, or bare-metal)**: Check your installed PostgreSQL major version (`psql --version` or `pg_lsclusters`) and install the matching package:
  ```bash
  sudo apt update
  sudo apt install -y postgresql-16-pgvector   # replace 16 with your PostgreSQL major version (e.g. 15, 16, 17)
  ```
  *(Restart PostgreSQL with `sudo systemctl restart postgresql` if the extension is not immediately detected, then retry Restore.)*

- **macOS (Homebrew)**:
  ```bash
  brew install pgvector
  ```

- **Windows**: Run PostgreSQL via Docker (`pgvector/pgvector:pg17`) or install the `pgvector` binaries matching your PostgreSQL major version into PostgreSQL's `lib/` and `share/extension/` directories.

**Option 2 — Remove `vector` extension lines from the `.sql` file (Only if no `vector` columns are used):**

If your collections do **not** use any `vector` field types and `pgvector` was only enabled by default during backup:
1. Open the `.sql` backup file and remove the `CREATE EXTENSION IF NOT EXISTS vector ...;` and `COMMENT ON EXTENSION vector ...;` lines.
2. Re-upload the edited `.sql` file in **Settings → Backups** and click **Restore**.
*(If any table contains a `vector(...)` column, restore will fail at `CREATE TABLE` — use Option 1 instead.)*

---

## Cron Jobs

Manage scheduled maintenance jobs in **Settings → Crons** (`/_/settings/crons`) with live **human-readable schedule & next run time** previews:
- `GET /api/crons` — List jobs (including editable built-in system jobs `__mbLogsPrune__` and `__mbAutoBackup__`).
- `POST /api/crons` / `PATCH /api/crons/:id` / `DELETE /api/crons/:id` — Create, edit schedule/enabled/retention (`max_backups`), or delete custom schedules.
- **Action Types**:
  - `http`: HTTP Request / Webhook with `method`, `payload`, **Custom Headers JSON**, and encrypted **Bearer Token** (`auth_token`).
  - `sql`: Scheduled PostgreSQL query.
  - `email`: Scheduled SMTP email (`target` = comma-separated recipients, `payload` = `{"subject":"...","body":"..."}`) using configured Mail Settings.
- `POST /api/crons/:id/run` — Trigger any job immediately on demand.
- `GET /api/crons/:id/logs` — View the latest 50 execution history records (status, duration in ms, timestamp).
- **Backup Retention (`__mbAutoBackup__`)**: Configure `max_backups` (default `7`, set `0` to keep all) to automatically prune older `microbase_*.sql` files after each scheduled or manual backup run.

---

## Schema Portability & PocketBase Migration

- **Export**: `GET /api/schema/export` (or `/_/settings/export`) downloads all collections, fields, indexes, and API rules as JSON.
- **Import**: `POST /api/schema/import` (or `/_/settings/import`) accepts both:
  - Native Microbase schema JSON (`{ "version": "1.0", "collections": [...] }`)
  - PocketBase `pb_schema.json` (JSON array `[...]`) — automatically skips PocketBase system collections/fields, supports mixed-case `A-Z` identifiers, supports `TEXT` & `BIGINT` relation foreign keys, and topologically orders table creation by FK dependencies.
