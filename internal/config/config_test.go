package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadEnvironment(t *testing.T) {
	t.Setenv("PORT", "4321")
	t.Setenv("DATABASE_URL", "postgres://test")
	t.Setenv("JWT_SECRET", "test-secret")
	t.Setenv("REDIS_URL", "")
	cfg := Load()
	if cfg.Port != "4321" || cfg.DatabaseURL != "postgres://test" || cfg.JWTSecret != "test-secret" || cfg.RedisURL != "" {
		t.Fatal("config mismatch")
	}
	t.Setenv("PORT", "")
	if Load().Port != "3000" {
		t.Fatal("missing default port")
	}
}

func TestInitAndLoadMicrobaseConfWithSecretsOverrides(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "microbase.conf")

	created, err := InitConfigFile(confPath, false)
	if err != nil {
		t.Fatalf("InitConfigFile failed: %v", err)
	}
	if created != confPath {
		t.Fatalf("expected %s, got %s", confPath, created)
	}

	// Second call without --force must fail cleanly
	if _, err := InitConfigFile(confPath, false); err == nil {
		t.Fatalf("expected error when microbase.conf already exists without force")
	}

	raw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "JWT_SECRET=") || !strings.Contains(string(raw), "ENCRYPTION_KEY=") {
		t.Fatalf("generated config missing auto-generated secrets")
	}

	// Append S3, SMTP, Redis, and OAuth overrides and load via LoadFrom
	extra := "\nREDIS_URL=redis://:pass@127.0.0.1:6379/0\nS3_ENDPOINT=https://s3.local\nS3_BUCKET=bkt\nS3_ACCESS_KEY=ak\nS3_SECRET_KEY=sk\nSMTP_HOST=smtp.local\nSMTP_PORT=2525\nSMTP_USERNAME=u\nSMTP_PASSWORD=p\nOAUTH_GOOGLE_CLIENT_ID=gid\nOAUTH_GOOGLE_CLIENT_SECRET=gsec\n"
	if err := os.WriteFile(confPath, append(raw, []byte(extra)...), 0o600); err != nil {
		t.Fatal(err)
	}

	// Ensure env vars are clean after test
	for _, k := range []string{"JWT_SECRET", "ENCRYPTION_KEY", "REDIS_URL", "S3_ENDPOINT", "S3_BUCKET", "S3_ACCESS_KEY", "S3_SECRET_KEY", "SMTP_HOST", "SMTP_PORT", "SMTP_USERNAME", "SMTP_PASSWORD", "OAUTH_GOOGLE_CLIENT_ID", "OAUTH_GOOGLE_CLIENT_SECRET", "DATABASE_URL", "HOST", "PORT", "CORS_ORIGINS", "DISABLE_ADMIN_UI", "DEV", "ALLOW_PRIVATE_WEBHOOKS", "DATA_DIR", "HOOKS_DIR", "MIGRATIONS_DIR"} {
		t.Setenv(k, "")
	}

	cfg := LoadFrom(confPath)
	if cfg.ConfigPath != confPath {
		t.Fatalf("expected ConfigPath=%s, got %s", confPath, cfg.ConfigPath)
	}
	if len(cfg.JWTSecret) != 64 || len(cfg.EncryptionKey) != 64 {
		t.Fatalf("expected 64-hex auto-generated JWT_SECRET and ENCRYPTION_KEY, got len %d / %d", len(cfg.JWTSecret), len(cfg.EncryptionKey))
	}
	if !cfg.DBManagedByConfig || !cfg.RedisManagedByConfig || !cfg.S3.Managed || !cfg.SMTP.Managed {
		t.Fatalf("expected DB/Redis/S3/SMTP managed by config: db=%v redis=%v s3=%v smtp=%v", cfg.DBManagedByConfig, cfg.RedisManagedByConfig, cfg.S3.Managed, cfg.SMTP.Managed)
	}
	if cfg.SMTP.Port != 2525 || cfg.S3.SecretKey != "sk" {
		t.Fatalf("unexpected SMTP/S3 parsed values: smtp=%+v s3=%+v", cfg.SMTP, cfg.S3)
	}
	if ov, ok := cfg.OAuthOverrides["google"]; !ok || !ov.Managed || ov.ClientSecret != "gsec" {
		t.Fatalf("expected google oauth override, got %+v", cfg.OAuthOverrides)
	}
}

func TestDotEnvIsIgnoredByAutoDiscovery(t *testing.T) {
	dir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PORT=9999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolved := resolveConfigFile(""); filepath.Base(resolved) == ".env" {
		t.Fatalf("expected .env to be ignored by auto-discovery, got %q", resolved)
	}
}
