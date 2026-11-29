package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// S3EnvConfig holds optional config-file/env-managed S3 credentials (never persisted to PostgreSQL).
type S3EnvConfig struct {
	Managed        bool
	Enabled        bool
	Endpoint       string
	Bucket         string
	Region         string
	AccessKey      string
	SecretKey      string
	ForcePathStyle bool
}

// SMTPEnvConfig holds optional config-file/env-managed SMTP credentials (never persisted to PostgreSQL).
type SMTPEnvConfig struct {
	Managed       bool
	Enabled       bool
	Host          string
	Port          int
	Username      string
	Password      string
	SenderName    string
	SenderAddress string
}

// OAuthEnvOverride holds optional config-file/env-managed OAuth2/OIDC credentials for a provider.
type OAuthEnvOverride struct {
	Managed       bool
	Enabled       *bool
	ClientID      string
	ClientSecret  string
	IssuerURL     string
	AuthURL       string
	TokenURL      string
	UserInfoURL   string
	ProfileAPIURL string
	ProfileAPIKey string
}

type Config struct {
	Host                 string
	Port                 string
	DatabaseURL          string
	RedisURL             string
	JWTSecret            string
	EncryptionKey        string
	DataDir              string
	HooksDir             string
	MigrationsDir        string
	Origins              string
	Dev                  bool
	DisableAdminUI       bool
	EnvFile              string
	ConfigPath           string
	ConfigPermWarning    string
	RedisManagedByConfig bool
	DBManagedByConfig    bool
	S3                   S3EnvConfig
	SMTP                 SMTPEnvConfig
	OAuthOverrides       map[string]OAuthEnvOverride
}

// DefaultSystemConfigPath returns the OS-standard production config path:
//   - Linux/macOS: /etc/microbase/microbase.conf
//   - Windows:     %ProgramData%\microbase\microbase.conf
func DefaultSystemConfigPath() string {
	if runtime.GOOS == "windows" {
		pd := strings.TrimSpace(os.Getenv("ProgramData"))
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "microbase", "microbase.conf")
	}
	return "/etc/microbase/microbase.conf"
}

func randomHex32() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func renderInitialConfigTemplate(jwtSecret, encKey string) string {
	return fmt.Sprintf(`# ==============================================================================
# Microbase Configuration (microbase.conf)
# Linux/macOS recommended permissions:
#   sudo chown root:microbase /etc/microbase/microbase.conf
#   sudo chmod 640 /etc/microbase/microbase.conf
# ==============================================================================

# --- Database (Required) ---
DATABASE_URL=postgres://microbase:microbase@localhost:5432/microbase?sslmode=disable

# --- Security (Auto-generated on first run; keep safe & backed up separately from DB) ---
JWT_SECRET=%s
ENCRYPTION_KEY=%s

# --- Server ---
HOST=0.0.0.0
PORT=3000
CORS_ORIGINS=
DISABLE_ADMIN_UI=false
DEV=false
ALLOW_PRIVATE_WEBHOOKS=false

# --- Optional Redis Cache (setting REDIS_URL here locks Redis config as read-only in Admin UI) ---
# REDIS_URL=redis://:password@127.0.0.1:6379/0

# --- Optional S3 / R2 / MinIO Storage (kept out of PostgreSQL when set here) ---
# S3_ENABLED=true
# S3_ENDPOINT=https://s3.example.com
# S3_BUCKET=microbase
# S3_REGION=auto
# S3_ACCESS_KEY=
# S3_SECRET_KEY=
# S3_FORCE_PATH_STYLE=true

# --- Optional SMTP Mail (kept out of PostgreSQL when set here) ---
# SMTP_ENABLED=true
# SMTP_HOST=smtp.example.com
# SMTP_PORT=587
# SMTP_USERNAME=
# SMTP_PASSWORD=
# SMTP_SENDER_NAME=Microbase
# SMTP_SENDER_ADDRESS=noreply@example.com

# --- Optional OAuth2 / OIDC Credentials (kept out of PostgreSQL when set here) ---
# OAUTH_GOOGLE_CLIENT_ID=
# OAUTH_GOOGLE_CLIENT_SECRET=
# OAUTH_DISCORD_CLIENT_ID=
# OAUTH_DISCORD_CLIENT_SECRET=
# OAUTH_OIDC_CLIENT_ID=
# OAUTH_OIDC_CLIENT_SECRET=
# OAUTH_OIDC_ISSUER_URL=
# OAUTH_SCIKMITL_CLIENT_ID=
# OAUTH_SCIKMITL_CLIENT_SECRET=
# OAUTH_SCIKMITL_PROFILE_API_KEY=

# --- Optional Directories ---
DATA_DIR=./storage
HOOKS_DIR=./mb_hooks
MIGRATIONS_DIR=./mb_migrations
`, jwtSecret, encKey)
}

// InitConfigFile creates a new microbase.conf with freshly generated JWT_SECRET and ENCRYPTION_KEY (mode 0600).
func InitConfigFile(targetPath string, force bool) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		targetPath = DefaultSystemConfigPath()
	}
	if !force {
		if _, err := os.Stat(targetPath); err == nil {
			return targetPath, fmt.Errorf("config file already exists at %s (pass --force to overwrite)", targetPath)
		}
	}
	dir := filepath.Dir(targetPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", fmt.Errorf("create config directory %s: %w", dir, err)
		}
	}
	content := renderInitialConfigTemplate(randomHex32(), randomHex32())
	if err := os.WriteFile(targetPath, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("write config file %s: %w", targetPath, err)
	}
	return targetPath, nil
}

// EnsureFirstRunConfig creates microbase.conf on first run when no config file exists and core env vars are unset.
// It tries DefaultSystemConfigPath() first (e.g. /etc/microbase/microbase.conf on Linux) and falls back to ./microbase.conf
// if the current user lacks permission to write to the system directory.
func EnsureFirstRunConfig(explicitPath string) (createdPath string, fallbackNote string, err error) {
	if strings.TrimSpace(explicitPath) != "" {
		return "", "", nil
	}
	// If a microbase.conf already exists (local or OS system path), do not create a new one.
	for _, candidate := range []string{"microbase.conf", DefaultSystemConfigPath()} {
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return "", "", nil
		}
	}
	// If running in Docker / container with env vars injected directly, skip creating a disk config file.
	if os.Getenv("DATABASE_URL") != "" || os.Getenv("JWT_SECRET") != "" {
		return "", "", nil
	}

	sysPath := DefaultSystemConfigPath()
	if p, initErr := InitConfigFile(sysPath, false); initErr == nil {
		return p, "", nil
	} else {
		localPath, localErr := InitConfigFile("microbase.conf", false)
		if localErr != nil {
			return "", "", fmt.Errorf("failed to create config at %s (%v) and ./microbase.conf (%w)", sysPath, initErr, localErr)
		}
		note := fmt.Sprintf("could not create %s (%v); created ./%s instead — for system-wide Linux config run: sudo microbase init-config", sysPath, initErr, localPath)
		return localPath, note, nil
	}
}

// CheckConfigPermissions inspects a config file on Linux/macOS and warns if other users can read/write it or group can write it.
// Both 0600 (microbase:microbase) and 0640 (root:microbase) are accepted without warning.
func CheckConfigPermissions(path string) string {
	if runtime.GOOS == "windows" || strings.TrimSpace(path) == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	perm := info.Mode().Perm()
	if perm&0o007 != 0 || perm&0o020 != 0 {
		return fmt.Sprintf("config file %s has overly broad permissions (%04o); recommend chmod 600 (or chown root:microbase && chmod 640)", path, perm)
	}
	return ""
}

func resolveConfigFile(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	for _, candidate := range []string{"microbase.conf", DefaultSystemConfigPath()} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func Load() *Config {
	return LoadFrom("")
}

func LoadFrom(configFile string) *Config {
	resolved := resolveConfigFile(configFile)
	if configFile != "" {
		_ = godotenv.Overload(configFile)
	} else if resolved != "" {
		_ = godotenv.Load(resolved)
	}

	s3Cfg := loadS3FromEnv()
	smtpCfg := loadSMTPFromEnv()
	oauthOverrides := loadOAuthOverridesFromEnv()

	redisURL := getEnv("REDIS_URL", "")
	dbManaged := resolved != ""

	hooksDir := getEnv("HOOKS_DIR", "./mb_hooks")
	if os.Getenv("HOOKS_DIR") == "" {
		if _, err := os.Stat(hooksDir); os.IsNotExist(err) {
			if info, pbErr := os.Stat("./pb_hooks"); pbErr == nil && info.IsDir() {
				hooksDir = "./pb_hooks"
			}
		}
	}
	migrationsDir := getEnv("MIGRATIONS_DIR", "./mb_migrations")
	if os.Getenv("MIGRATIONS_DIR") == "" {
		if _, err := os.Stat(migrationsDir); os.IsNotExist(err) {
			if info, pbErr := os.Stat("./pb_migrations"); pbErr == nil && info.IsDir() {
				migrationsDir = "./pb_migrations"
			}
		}
	}

	return &Config{
		Host:                 getEnv("HOST", "0.0.0.0"),
		Port:                 getEnv("PORT", "3000"),
		DatabaseURL:          getEnv("DATABASE_URL", ""),
		RedisURL:             redisURL,
		JWTSecret:            getEnv("JWT_SECRET", ""),
		EncryptionKey:        getEnv("ENCRYPTION_KEY", ""),
		DataDir:              getEnv("DATA_DIR", "./storage"),
		HooksDir:             hooksDir,
		MigrationsDir:        migrationsDir,
		Origins:              getEnv("CORS_ORIGINS", ""),
		Dev:                  parseBoolEnv("DEV"),
		DisableAdminUI:       parseBoolEnv("DISABLE_ADMIN_UI"),
		EnvFile:              configFile,
		ConfigPath:           resolved,
		ConfigPermWarning:    CheckConfigPermissions(resolved),
		RedisManagedByConfig: strings.TrimSpace(redisURL) != "",
		DBManagedByConfig:    dbManaged,
		S3:                   s3Cfg,
		SMTP:                 smtpCfg,
		OAuthOverrides:       oauthOverrides,
	}
}

func loadS3FromEnv() S3EnvConfig {
	ep := strings.TrimSpace(os.Getenv("S3_ENDPOINT"))
	bucket := strings.TrimSpace(os.Getenv("S3_BUCKET"))
	ak := strings.TrimSpace(os.Getenv("S3_ACCESS_KEY"))
	sk := strings.TrimSpace(os.Getenv("S3_SECRET_KEY"))
	if ep == "" && bucket == "" && ak == "" && sk == "" {
		return S3EnvConfig{}
	}
	enabled := true
	if raw := strings.TrimSpace(os.Getenv("S3_ENABLED")); raw != "" {
		enabled = parseBoolStr(raw)
	}
	region := strings.TrimSpace(os.Getenv("S3_REGION"))
	if region == "" {
		region = "auto"
	}
	return S3EnvConfig{
		Managed:        true,
		Enabled:        enabled,
		Endpoint:       ep,
		Bucket:         bucket,
		Region:         region,
		AccessKey:      ak,
		SecretKey:      sk,
		ForcePathStyle: parseBoolEnv("S3_FORCE_PATH_STYLE"),
	}
}

func loadSMTPFromEnv() SMTPEnvConfig {
	host := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	user := strings.TrimSpace(os.Getenv("SMTP_USERNAME"))
	pass := strings.TrimSpace(os.Getenv("SMTP_PASSWORD"))
	if host == "" && user == "" && pass == "" {
		return SMTPEnvConfig{}
	}
	enabled := true
	if raw := strings.TrimSpace(os.Getenv("SMTP_ENABLED")); raw != "" {
		enabled = parseBoolStr(raw)
	}
	port, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("SMTP_PORT")))
	if port <= 0 {
		port = 587
	}
	return SMTPEnvConfig{
		Managed:       true,
		Enabled:       enabled,
		Host:          host,
		Port:          port,
		Username:      user,
		Password:      pass,
		SenderName:    getEnv("SMTP_SENDER_NAME", "Microbase"),
		SenderAddress: strings.TrimSpace(os.Getenv("SMTP_SENDER_ADDRESS")),
	}
}

func loadOAuthOverridesFromEnv() map[string]OAuthEnvOverride {
	// `scikmitl` is a configurable provider slot only; no institution endpoint
	// or credential is embedded in the binary.
	providers := []string{"google", "discord", "oidc", "scikmitl"}
	out := make(map[string]OAuthEnvOverride)
	for _, p := range providers {
		prefix := "OAUTH_" + strings.ToUpper(p) + "_"
		cid := strings.TrimSpace(os.Getenv(prefix + "CLIENT_ID"))
		csec := strings.TrimSpace(os.Getenv(prefix + "CLIENT_SECRET"))
		issuer := strings.TrimSpace(os.Getenv(prefix + "ISSUER_URL"))
		authU := strings.TrimSpace(os.Getenv(prefix + "AUTH_URL"))
		tokU := strings.TrimSpace(os.Getenv(prefix + "TOKEN_URL"))
		uiU := strings.TrimSpace(os.Getenv(prefix + "USERINFO_URL"))
		profU := strings.TrimSpace(os.Getenv(prefix + "PROFILE_API_URL"))
		profKey := strings.TrimSpace(os.Getenv(prefix + "PROFILE_API_KEY"))
		if cid == "" && csec == "" && issuer == "" && authU == "" && tokU == "" && profKey == "" {
			continue
		}
		var enabledPtr *bool
		if raw := strings.TrimSpace(os.Getenv(prefix + "ENABLED")); raw != "" {
			b := parseBoolStr(raw)
			enabledPtr = &b
		} else if cid != "" && csec != "" {
			b := true
			enabledPtr = &b
		}
		out[p] = OAuthEnvOverride{
			Managed:       true,
			Enabled:       enabledPtr,
			ClientID:      cid,
			ClientSecret:  csec,
			IssuerURL:     issuer,
			AuthURL:       authU,
			TokenURL:      tokU,
			UserInfoURL:   uiU,
			ProfileAPIURL: profU,
			ProfileAPIKey: profKey,
		}
	}
	return out
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

func parseBoolEnv(key string) bool {
	return parseBoolStr(os.Getenv(key))
}

func parseBoolStr(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "1" || v == "true" || v == "yes"
}
