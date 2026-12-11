# Multi-Instance Microbase on Shared PostgreSQL

This template runs multiple isolated Microbase instances (`microbase-printer` on `:5415` and `microbase-initd` on `:5416`) backed by a single PostgreSQL container (`pgvector/pgvector:pg16`).

Each instance gets:
- Its own PostgreSQL **database** and **least-privilege DB user** (`microbase_printer`, `microbase_initd`)
- Its own **`JWT_SECRET`**, **`DATA_DIR` volume**, **`HOOKS_DIR`**, and **host port**

## Quick Start

1. Copy `.env.example` to `.env` and replace all secrets (`POSTGRES_PASSWORD`, `*_DB_PASSWORD`, `*_JWT_SECRET`):
   ```bash
   cp .env.example .env
   ```
2. Update the passwords in `init-dbs.sql` to match your `.env`.
3. Create optional hook folders:
   ```bash
   mkdir -p hooks/printer hooks/initd
   ```
4. Start the stack:
   ```bash
   docker compose up -d
   ```
5. Access each Admin UI separately:
   - Printer: `http://localhost:5415/_/`
   - Init-D: `http://localhost:5416/_/`
