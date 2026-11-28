# Getting Started & Deployment

## Prerequisites

- **PostgreSQL 15+** (`pgvector` is optional and enabled lazily only when you create a collection with a `vector` field; pre-installed in `docker-compose.yml` via `pgvector/pgvector:pg17`).
- **Go 1.24+** (for building the server binary from source).
- **Node.js 22+** (only needed when rebuilding the embedded SvelteKit Admin UI).
- **Optional**: `pg_dump` and `psql` CLI tools on `PATH` for UI-triggered Backups & Restore.
- **Optional**: Redis server (can also be connected later at runtime via `/_/settings/database`).

---

## PostgreSQL Setup (From Scratch: Install, User, Database & Tables)

Microbase uses **PostgreSQL 15+** (with `pgvector` recommended for vector/AI fields). You do **not** need to create any tables manually — Microbase automatically creates and migrates all core system tables on startup.

### Step 1: Install PostgreSQL (+ `pgvector`)

**Ubuntu / Debian Linux:**
```bash
sudo apt update
# Match the pgvector package to your PostgreSQL major version (e.g. 15, 16, or 17)
sudo apt install -y postgresql postgresql-contrib postgresql-16-pgvector
sudo systemctl enable --now postgresql
```

**macOS (Homebrew):**
```bash
brew install postgresql@16 pgvector
brew services start postgresql@16
```

**Windows:**
- Download and run the official installer from [postgresql.org/download/windows](https://www.postgresql.org/download/windows/) (or run PostgreSQL in Docker/WSL2).

**Docker (Fastest — includes `pgvector` pre-installed):**
```bash
docker run -d --name microbase-pg \
  -e POSTGRES_USER=microbase \
  -e POSTGRES_PASSWORD=strong_password_here \
  -e POSTGRES_DB=microbase \
  -p 5432:5432 \
  -v microbase_pgdata:/var/lib/postgresql/data \
  pgvector/pgvector:pg16
```
*(If using Docker above, skip Step 2 — the user and database are already created.)*

### Step 2: Create the Database User & Database

Open `psql` as the `postgres` superuser:
```bash
sudo -u postgres psql
```

Run the following SQL to create a dedicated user (`microbase`), database (`microbase`), grant permissions, and enable `pgvector`:
```sql
-- 1. Create a dedicated PostgreSQL role/user for Microbase
CREATE USER microbase WITH PASSWORD 'strong_password_here';

-- 2. Create the database owned by that user
CREATE DATABASE microbase OWNER microbase;

-- 3. Connect to the new database
\c microbase

-- 4. Grant schema privileges (required on PostgreSQL 15+)
GRANT ALL PRIVILEGES ON SCHEMA public TO microbase;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO microbase;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON SEQUENCES TO microbase;

-- 5. Enable pgvector extension (optional, required only for vector fields)
CREATE EXTENSION IF NOT EXISTS vector;

\q
```

### Step 3: Verify Connection & Tables Auto-Creation

Put the connection string in `microbase.conf` (or pass `--db`):
```env
DATABASE_URL=postgres://microbase:strong_password_here@localhost:5432/microbase?sslmode=disable
JWT_SECRET=replace-with-openssl-rand-base64-32
```

Start Microbase:
```bash
./microbase
```

On first boot, Microbase automatically creates all required core tables:
- `_collections` — collection schemas, fields, indexes, and API rules
- `_superusers` — admin dashboard accounts
- `users` — built-in end-user auth collection
- `_settings` — app, mail, storage, Redis, and logs settings
- `_oauth_providers`, `_oauth_accounts`, `_auth_origins` — OAuth2/OIDC & login fingerprints
- `_webhooks`, `_cron_jobs`, `_logs`, `_migrations` — automation, logs, and migration history

User-defined collections can then be created via **Admin UI (`/_/`)**, **REST API**, **Schema Import**, or **`./microbase migrate up`**.

*(Tip: If you start `./microbase` without `DATABASE_URL`, the Admin UI displays a **PostgreSQL Not Connected** setup guide instead of a generic fetch error, and `/api/*` returns `503 DATABASE_NOT_CONFIGURED`.)*

---

## Configuration (`microbase.conf` & OS Env Vars)

Microbase reads configuration from `microbase.conf` (lookup: `--config/-c` → `./microbase.conf` → `/etc/microbase/microbase.conf` on Linux/macOS or `%ProgramData%\microbase\microbase.conf` on Windows) and OS environment variables (for Docker/Kubernetes/systemd). On first run without an existing config file, Microbase automatically creates `microbase.conf` with freshly generated `JWT_SECRET` and `ENCRYPTION_KEY`. Any variable can also be overridden via CLI flags (see [CLI, Migrations & JS Hooks](cli-hooks-migrations.md)).

```env
DATABASE_URL=postgres://microbase:microbase@localhost:5432/microbase?sslmode=disable
JWT_SECRET=replace-with-a-long-random-secret-at-least-32-chars
HOST=0.0.0.0
PORT=3000
CORS_ORIGINS=
DISABLE_ADMIN_UI=false
DEV=false
REDIS_URL=
DATA_DIR=./storage
HOOKS_DIR=./mb_hooks
MIGRATIONS_DIR=./mb_migrations
```

| Variable | Required | Default | Description |
|---|---|---|---|
| `DATABASE_URL` | Yes | — | PostgreSQL connection URI. Microbase automatically runs core schema setup on startup (and enables `pgvector` lazily only when a `vector` field is created). |
| `JWT_SECRET` | Recommended | *(random)* | Signing key for JWT access tokens (generate with `openssl rand -base64 32`). Never leave empty in production or tokens will invalidate on restart. |
| `HOST` | No | `0.0.0.0` | HTTP listen host (CLI: `--host` or `--http host:port`). |
| `PORT` | No | `3000` | HTTP listen port (CLI: `--port` or `--http host:port`). |
| `CORS_ORIGINS` | No | `*` | Comma-separated list of allowed CORS origins (CLI: `--origins`). Leave empty to allow all origins. |
| `DISABLE_ADMIN_UI` | No | `false` | Set `true` (or pass `--no-ui`) to disable the embedded Admin UI (`/_/`) for headless API-only deployments. |
| `DEV` | No | `false` | Set `true` (or pass `--dev`) for verbose debug logging. |
| `REDIS_URL` | No | `""` | Optional initial Redis URI (`redis://localhost:6379/0`). Leave empty for in-memory cache; can be hot-swapped live in **Settings → Database & Cache**. |
| `DATA_DIR` | No | `./storage` | Local file storage directory (CLI: `--dir`). |
| `HOOKS_DIR` | No | `./mb_hooks` | Directory for embedded JS hooks (`*.js`, CLI: `--hooksDir`). |
| `MIGRATIONS_DIR` | No | `./mb_migrations` | Directory for file-based `.sql` / `.json` migrations (CLI: `--migrationsDir`). |

> **Upgrading an existing server**: Run `./microbase update` (or `./microbase update --dry-run`) — your existing `microbase.conf` and database are preserved untouched.

---

## Option 1: Docker / Docker Compose

```yaml
services:
  postgres:
    image: pgvector/pgvector:pg16
    environment:
      POSTGRES_USER: microbase
      POSTGRES_PASSWORD: change_me
      POSTGRES_DB: microbase
    volumes:
      - pgdata:/var/lib/postgresql/data
    restart: unless-stopped

  microbase:
    image: ghcr.io/techasit5415/microbase:latest
    depends_on:
      - postgres
    ports:
      - "3000:3000"
    environment:
      PORT: "3000"
      DATABASE_URL: "postgres://microbase:change_me@postgres:5432/microbase?sslmode=disable"
      JWT_SECRET: "replace-with-openssl-rand-hex-32"
    volumes:
      - ./mb_data:/app/uploads
    restart: unless-stopped

volumes:
  pgdata:
```

---

## Option 2: Building the Single Binary from Source

```bash
# 1. Build the static SvelteKit Admin UI into ui/build
cd ui
npm install
npm run check
npm run build
cd ..

# 2. Compile a static Go binary with embedded UI (atomic swap avoids "text file busy")
CGO_ENABLED=0 go build -trimpath \
  -ldflags="-s -w -X github.com/techasit5415/microbase/internal/config.Version=v0.12.15" \
  -o microbase.new ./cmd/server && mv -f microbase.new microbase

# 3. Start Microbase
./microbase
```

---

## First-Time Superuser Setup (8-Digit OTP)

When Microbase starts with an empty `_superusers` table, it generates a cryptographically random **8-digit Setup OTP** valid for **5 minutes** and prints it to stdout:

```text
============================================================
FIRST-TIME SUPERUSER SETUP REQUIRED
Open:      http://localhost:3000/_/
Setup OTP: 51384844  (valid for 5 minutes)
============================================================
```

1. Open `http://localhost:3000/_/`.
2. Enter your Superuser email, password (min 8 chars), confirm password, and the 8-digit OTP.
3. Once the first Superuser is created, `POST /api/superusers/setup` is **permanently locked** (`403 SETUP_LOCKED`).
4. To add more Superusers later, sign in to `/_/` and open **System → `_superusers` → `+ New record`**.

---

## Production Deployment

### Linux `systemd` Service

Create `/etc/systemd/system/microbase.service`:

```ini
[Unit]
Description=Microbase BaaS
After=network.target postgresql.service

[Service]
Type=simple
User=microbase
Group=microbase
WorkingDirectory=/var/lib/microbase
EnvironmentFile=/etc/microbase/microbase.conf
ExecStart=/usr/local/bin/microbase --config /etc/microbase/microbase.conf
Restart=always
RestartSec=3
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now microbase
sudo journalctl -u microbase -f
```

### Nginx Reverse Proxy (with SSE Realtime Support)

```nginx
server {
    listen 80;
    server_name api.example.com;

    client_max_body_size 50M;

    # Server-Sent Events (/api/realtime) must disable proxy buffering
    location /api/realtime {
        proxy_pass http://127.0.0.1:3000;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 24h;
    }

    location / {
        proxy_pass http://127.0.0.1:3000;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

### Caddy Reverse Proxy

```caddyfile
api.example.com {
    reverse_proxy 127.0.0.1:3000 {
        flush_interval -1
    }
}
```

### Production Security Checklist

Before exposing Microbase to the public internet:
- **HTTPS / TLS**: Always terminate TLS at Nginx, Caddy, or Cloudflare and pass `X-Forwarded-Proto: https` (enable **Trusted Proxy** in **Settings → Application** so `Secure` flags on the `HttpOnly` admin cookie and real client IP rate limiting work accurately).
- **Strong Secrets & `microbase.conf`**: On first run (when no config file exists), Microbase auto-creates `/etc/microbase/microbase.conf` on Linux/macOS (or `%ProgramData%\microbase\microbase.conf` on Windows, falling back to `./microbase.conf` if `/etc` is not writable) with freshly generated 64-hex `JWT_SECRET` and `ENCRYPTION_KEY`. On Linux, lock permissions with `sudo chown root:microbase /etc/microbase/microbase.conf && sudo chmod 640 /etc/microbase/microbase.conf` (or run `sudo microbase init-config`). Defining `S3_*`, `SMTP_*`, `REDIS_URL`, or `OAUTH_*` in `microbase.conf` keeps all secrets out of PostgreSQL and locks those settings as `managed_by_config` (`409 CONFIG_MANAGED`) in the Admin UI.
- **Strict CORS & OAuth Origins**: Set `CORS_ORIGINS=https://app.example.com` (also enforced as the OAuth `redirect_to` allowlist) and configure `AppURL` in **Settings → Application**.
- **Admin UI Sessions**: `/_/` authenticates via an `HttpOnly; SameSite=Strict` cookie (`mb_admin_token`) + `X-Requested-With: Microbase` CSRF header (no Superuser JWT stored in `localStorage`).
- **Automated CVE Scanning**: GitHub Actions workflow `.github/workflows/security.yml` runs `govulncheck ./...` and `npm audit --audit-level=high` on every push, PR, and weekly schedule.

---

## Next Steps

- Explore the **[Admin Dashboard Guide](admin-ui.md)** (`/_/collections`, `/_/logs`, `/_/sql`, `/_/settings/:section`).
- Configure **[API Rules & Access Control](api-rules.md)** before exposing collections to client apps.
- Browse the full **[REST API Reference](api-reference.md)**.
