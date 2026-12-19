package database

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Connect opens a PostgreSQL connection pool and executes system table migrations.
func Connect(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	if databaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is empty")
	}

	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url failed: %w", err)
	}
	// Use unnamed parameterized statements so dynamic ALTER TABLE DDL never hits
	// PostgreSQL SQLSTATE 0A000 ("cached plan must not change result type").
	poolCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create pool failed: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres failed: %w", err)
	}

	if err := runMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	slog.Info("postgresql connected")
	return pool, nil
}

func runMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	// pgvector is enabled lazily on demand when a collection with a "vector" field is created/updated,
	// so databases that do not use vector fields stay portable across PostgreSQL servers without pgvector.
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS _collections (
			id         BIGSERIAL PRIMARY KEY,
			name       TEXT UNIQUE NOT NULL,
			fields     JSONB NOT NULL DEFAULT '[]'::jsonb,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		// Auth collections are user-defined.  In particular, do not create a
		// Auth collections are user-defined and created only when needed.
		`CREATE TABLE IF NOT EXISTS _superusers (
			id            TEXT PRIMARY KEY,
			email         TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		`ALTER TABLE _superusers ADD COLUMN IF NOT EXISTS session_version BIGINT NOT NULL DEFAULT 0;`,
		// Upgrade the old sequential superuser key in place.  Sessions are
		// intentionally invalidated because their subject changes.
		`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = '_superusers'
				  AND column_name = 'id' AND data_type <> 'text'
			) THEN
				ALTER TABLE _superusers ALTER COLUMN id DROP DEFAULT;
				ALTER TABLE _superusers ALTER COLUMN id TYPE TEXT USING id::text;
				UPDATE _superusers
				SET id = substring(md5(random()::text || clock_timestamp()::text || id) FOR 15);
			END IF;
		END $$;`,
		`ALTER TABLE _collections ADD COLUMN IF NOT EXISTS api_rules JSONB NOT NULL DEFAULT '{}'::jsonb;
		ALTER TABLE _collections ADD COLUMN IF NOT EXISTS indexes JSONB NOT NULL DEFAULT '[]'::jsonb;`,
		`ALTER TABLE _collections ADD COLUMN IF NOT EXISTS type TEXT NOT NULL DEFAULT 'base';`,
		`ALTER TABLE _collections ADD COLUMN IF NOT EXISTS view_query TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _collections ADD COLUMN IF NOT EXISTS id_type TEXT NOT NULL DEFAULT 'text';`,
		`ALTER TABLE _collections ADD COLUMN IF NOT EXISTS id_autogenerate_pattern TEXT NOT NULL DEFAULT '';`,
		// `role` used to be injected into every auth collection.  It was a
		// legacy `users` contract, not a system field.  Auth collection roles
		// now belong in an explicitly-created application field and API rules.
		`DO $$
		DECLARE r RECORD;
		BEGIN
			FOR r IN
				SELECT name
				FROM _collections
				WHERE type = 'auth'
				  AND NOT EXISTS (
					SELECT 1
					FROM jsonb_array_elements(fields) AS field
					WHERE field->>'name' = 'role'
				  )
			LOOP
				EXECUTE format('ALTER TABLE %I DROP COLUMN IF EXISTS role', r.name);
			END LOOP;
		END $$;`,
		`CREATE TABLE IF NOT EXISTS _oauth_providers (
			name          TEXT PRIMARY KEY,
			display_name  TEXT NOT NULL,
			enabled       BOOLEAN NOT NULL DEFAULT FALSE,
			client_id     TEXT NOT NULL DEFAULT '',
			client_secret TEXT NOT NULL DEFAULT '',
			issuer_url    TEXT NOT NULL DEFAULT '',
			updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS auth_url TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS token_url TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS userinfo_url TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS scopes TEXT NOT NULL DEFAULT 'openid email profile';`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS field_mapping JSONB NOT NULL DEFAULT '{}'::jsonb;`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS allowed_claims JSONB NOT NULL DEFAULT '{}'::jsonb;`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS profile_api_url TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _oauth_providers ADD COLUMN IF NOT EXISTS profile_api_key TEXT NOT NULL DEFAULT '';`,
		`CREATE TABLE IF NOT EXISTS _webhooks (
			id         BIGSERIAL PRIMARY KEY,
			collection TEXT NOT NULL,
			event      TEXT NOT NULL,
			url        TEXT NOT NULL,
			enabled    BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS secret TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS headers JSONB NOT NULL DEFAULT '{}'::jsonb;`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS max_retries INT NOT NULL DEFAULT 3;`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS last_run_at TIMESTAMPTZ;`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS last_status TEXT NOT NULL DEFAULT '';`,
		`INSERT INTO _oauth_providers (name, display_name) VALUES
			('google', 'Google'),
			('discord', 'Discord'),
			('oidc', 'OpenID Connect (OIDC)')
		ON CONFLICT (name) DO NOTHING;`,
		`CREATE TABLE IF NOT EXISTS _crons (
			id          TEXT PRIMARY KEY,
			expression  TEXT NOT NULL,
			kind        TEXT NOT NULL DEFAULT 'http',
			target      TEXT NOT NULL DEFAULT '',
			method      TEXT NOT NULL DEFAULT 'POST',
			payload     TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			enabled     BOOLEAN NOT NULL DEFAULT TRUE,
			last_run_at TIMESTAMPTZ,
			last_status TEXT NOT NULL DEFAULT '',
			created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		`CREATE TABLE IF NOT EXISTS _oauth_accounts (
			id               BIGSERIAL PRIMARY KEY,
			user_id          TEXT NOT NULL,
			auth_collection  TEXT NOT NULL DEFAULT '',
			provider         TEXT NOT NULL,
			provider_user_id TEXT NOT NULL,
			created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (provider, provider_user_id)
		);`,
		`ALTER TABLE _oauth_accounts ADD COLUMN IF NOT EXISTS auth_collection TEXT NOT NULL DEFAULT '';`,
		`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = '_oauth_accounts' AND column_name = 'user_id' AND data_type <> 'text'
			) THEN
				ALTER TABLE _oauth_accounts DROP CONSTRAINT IF EXISTS _oauth_accounts_user_id_fkey;
				ALTER TABLE _oauth_accounts ALTER COLUMN user_id TYPE TEXT USING user_id::text;
			END IF;
		END $$;`,
		`CREATE TABLE IF NOT EXISTS _auth_origins (
			id             BIGSERIAL PRIMARY KEY,
			collection_ref TEXT NOT NULL,
			record_ref     TEXT NOT NULL,
			fingerprint    TEXT NOT NULL,
			ip             TEXT NOT NULL DEFAULT '',
			user_agent     TEXT NOT NULL DEFAULT '',
			created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (collection_ref, record_ref, fingerprint)
		);`,
	}

	migrations = append(migrations,
		`CREATE TABLE IF NOT EXISTS _logs (
			id BIGSERIAL PRIMARY KEY,
			status INTEGER NOT NULL,
			method TEXT NOT NULL,
			path TEXT NOT NULL,
			code TEXT NOT NULL DEFAULT '',
			message TEXT NOT NULL DEFAULT '',
			latency_ms BIGINT NOT NULL DEFAULT 0,
			ip TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_logs_created_at ON _logs (created_at DESC);

		CREATE TABLE IF NOT EXISTS _settings (
			key        TEXT PRIMARY KEY,
			value      TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT 'generic';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS auth_role TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS auth_email TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS auth_id TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS auth_collection TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS exec_time_ms DOUBLE PRECISION NOT NULL DEFAULT 0;`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS full_url TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS referer TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS remote_ip TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS user_agent TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _logs ADD COLUMN IF NOT EXISTS level INT NOT NULL DEFAULT 0;`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS auth_token TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS filter_expr TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE _webhooks ADD COLUMN IF NOT EXISTS payload_template TEXT NOT NULL DEFAULT '';`,
		`CREATE TABLE IF NOT EXISTS _webhook_logs (
			id BIGSERIAL PRIMARY KEY,
			webhook_id BIGINT NOT NULL REFERENCES _webhooks(id) ON DELETE CASCADE,
			collection TEXT NOT NULL DEFAULT '',
			event TEXT NOT NULL DEFAULT '',
			status_code INT NOT NULL DEFAULT 0,
			status_text TEXT NOT NULL DEFAULT '',
			duration_ms BIGINT NOT NULL DEFAULT 0,
			request_body TEXT NOT NULL DEFAULT '',
			response_body TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_webhook_logs_wid ON _webhook_logs (webhook_id, created_at DESC);`,
		`ALTER TABLE _crons ADD COLUMN IF NOT EXISTS max_backups INT NOT NULL DEFAULT 7;`,
		`ALTER TABLE _crons ADD COLUMN IF NOT EXISTS headers JSONB NOT NULL DEFAULT '{}'::jsonb;`,
		`ALTER TABLE _crons ADD COLUMN IF NOT EXISTS auth_token TEXT NOT NULL DEFAULT '';`,
		`INSERT INTO _crons (id, expression, kind, target, method, payload, description, enabled, max_backups) VALUES
			('__mbLogsPrune__', '0 3 * * *', 'system', '', '', '', 'Prune _logs older than 7 days', TRUE, 0),
			('__mbAutoBackup__', '0 2 * * *', 'system', '', '', '', 'Create PostgreSQL SQL snapshot via pg_dump', TRUE, 7)
		ON CONFLICT (id) DO NOTHING;`,
		`CREATE TABLE IF NOT EXISTS _cron_logs (
			id BIGSERIAL PRIMARY KEY,
			cron_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT '',
			duration_ms BIGINT NOT NULL DEFAULT 0,
			success BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_cron_logs_cid ON _cron_logs (cron_id, created_at DESC);`,
		`CREATE TABLE IF NOT EXISTS _api_keys (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			key_prefix TEXT NOT NULL,
			key_hash TEXT UNIQUE NOT NULL,
			permissions JSONB NOT NULL DEFAULT '{}'::jsonb,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			expires_at TIMESTAMPTZ,
			last_used_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_api_keys_hash ON _api_keys (key_hash);`,
		`CREATE TABLE IF NOT EXISTS _rpc_functions (
			name TEXT PRIMARY KEY,
			schema_name TEXT NOT NULL DEFAULT 'public',
			access_rule TEXT NOT NULL DEFAULT 'locked',
			description TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
		`CREATE TABLE IF NOT EXISTS _storage_buckets (
			name TEXT PRIMARY KEY,
			public BOOLEAN NOT NULL DEFAULT FALSE,
			max_file_size BIGINT NOT NULL DEFAULT 20971520,
			allowed_mime_types JSONB NOT NULL DEFAULT '[]'::jsonb,
			api_rules JSONB NOT NULL DEFAULT '{}'::jsonb,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`,
	)

	for _, sql := range migrations {
		if _, err := pool.Exec(ctx, sql); err != nil {
			return fmt.Errorf("migration failed: %w", err)
		}
	}
	return nil
}
