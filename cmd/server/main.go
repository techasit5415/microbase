package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/cache"
	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/database"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/routes"
	"github.com/techasit5415/microbase/internal/services"
)

func printUsage() {
	fmt.Printf(`Microbase %s — Single-binary PostgreSQL + pgvector BaaS

Usage:
  microbase [command] [flags]

Commands:
  serve                Start the Microbase HTTP server (default)
  init-config          Generate microbase.conf (default: /etc/microbase/microbase.conf or %%ProgramData%%\microbase\microbase.conf)
  update               Check or self-update binary from GitHub Releases
  superuser upsert     Create or reset a superuser account from CLI
  migrate              Run file-based database migrations (up|down|status|create|snapshot)
  version              Print version and exit

Global / Serve Flags:
  -v, --version            Print version and exit
  -h, --help               Show this help message
  -c, --config <path>      Path to microbase.conf (auto: ./microbase.conf -> system path)
      --db <url>           Override PostgreSQL DATABASE_URL
      --dir <path>         Data/storage directory (default "./storage")
      --dev                Enable verbose debug logging
      --http <addr>        Listen address host:port (e.g. "0.0.0.0:3000" or ":8090")
      --host <host>        Listen host (default "0.0.0.0")
      --port <port>        Listen port (default "3000")
      --origins <list>     Comma-separated CORS allowed origins
      --no-ui              Disable embedded Admin UI (/_/) for headless API mode
      --hooksDir <path>    Directory for JS hooks (default "./mb_hooks")
      --migrationsDir <p>  Directory for SQL/JSON migrations (default "./mb_migrations")

Update Flags:
      --check              Only check if a newer release is available
      --dry-run            Download and verify SHA-256 & binary without replacing the executable
      --to <tag>           Update or rollback to a specific release tag (e.g. v0.12.15)
`, config.Version)
}

func main() {
	// Clean up leftover Windows self-update .old binary if present.
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe + ".old")
	}
	args := os.Args[1:]

	// Quick top-level shorthands: -v / --version / version / --update / -h / --help
	if len(args) > 0 {
		switch args[0] {
		case "-v", "--version", "version":
			fmt.Printf("microbase %s\n", config.Version)
			return
		case "-h", "--help", "help":
			printUsage()
			return
		case "--update":
			args = append([]string{"update"}, args[1:]...)
		}
	}

	cmd := "serve"
	cmdArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		cmdArgs = args[1:]
	}

	switch cmd {
	case "serve":
		runServe(cmdArgs)
	case "init-config":
		runInitConfigCLI(cmdArgs)
	case "update":
		fs := flag.NewFlagSet("update", flag.ExitOnError)
		checkOnly := fs.Bool("check", false, "Only check for updates")
		dryRun := fs.Bool("dry-run", false, "Download and verify SHA-256 without replacing binary")
		targetTag := fs.String("to", "", "Target release tag")
		_ = fs.Parse(cmdArgs)
		if err := runUpdateCommand(*checkOnly, *dryRun, *targetTag); err != nil {
			fmt.Fprintf(os.Stderr, "update error: %v\n", err)
			os.Exit(1)
		}
	case "superuser":
		runSuperuserCLI(cmdArgs)
	case "migrate":
		runMigrateCLI(cmdArgs)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage()
		os.Exit(1)
	}
}

func runInitConfigCLI(args []string) {
	fs := flag.NewFlagSet("init-config", flag.ExitOnError)
	targetPath := fs.String("path", config.DefaultSystemConfigPath(), "Destination path for microbase.conf")
	force := fs.Bool("force", false, "Overwrite existing config file")
	_ = fs.Parse(args)

	created, err := config.InitConfigFile(*targetPath, *force)
	if err != nil {
		fmt.Fprintf(os.Stderr, "init-config error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Created %s (mode 0600) with auto-generated JWT_SECRET and ENCRYPTION_KEY.\n", created)
}

func runSuperuserCLI(args []string) {
	fs := flag.NewFlagSet("superuser", flag.ExitOnError)
	configPath := fs.String("config", "", "Path to microbase.conf")
	configPathShort := fs.String("c", "", "Path to microbase.conf")
	dbURL := fs.String("db", "", "PostgreSQL DATABASE_URL")
	_ = fs.Parse(args)
	pos := fs.Args()

	if len(pos) < 3 || pos[0] != "upsert" {
		fmt.Fprintln(os.Stderr, "Usage: microbase superuser [--config microbase.conf] [--db url] upsert <email> <password>")
		os.Exit(1)
	}
	email := strings.ToLower(strings.TrimSpace(pos[1]))
	password := pos[2]
	if !strings.Contains(email, "@") || len(password) < 8 {
		fmt.Fprintln(os.Stderr, "error: valid email and password (min 8 chars) required")
		os.Exit(1)
	}

	cfgPath := *configPath
	if cfgPath == "" {
		cfgPath = *configPathShort
	}
	cfg := config.LoadFrom(cfgPath)
	if *dbURL != "" {
		cfg.DatabaseURL = *dbURL
	}
	if cfg.DatabaseURL == "" {
		fmt.Fprintln(os.Stderr, "error: DATABASE_URL is required")
		os.Exit(1)
	}

	ctx := context.Background()
	pool, err := database.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "postgresql connection failed: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	hash, err := services.HashPassword(password)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hash password failed: %v\n", err)
		os.Exit(1)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO _superusers (email, password_hash)
		VALUES ($1, $2)
		ON CONFLICT (email) DO UPDATE SET password_hash = EXCLUDED.password_hash, updated_at = NOW()`,
		email, hash,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "superuser upsert failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Superuser %q upserted successfully.\n", email)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	showVersion := fs.Bool("version", false, "Print version and exit")
	showVersionShort := fs.Bool("v", false, "Print version and exit")
	configFile := fs.String("config", "", "Path to microbase.conf")
	configFileShort := fs.String("c", "", "Path to microbase.conf")
	dbURL := fs.String("db", "", "Override DATABASE_URL")
	dataDir := fs.String("dir", "", "Data/storage directory")
	httpAddr := fs.String("http", "", "Listen address host:port")
	host := fs.String("host", "", "Listen host")
	port := fs.String("port", "", "Listen port")
	origins := fs.String("origins", "", "Comma-separated CORS allowed origins")
	noUI := fs.Bool("no-ui", false, "Disable embedded Admin UI (/_/)")
	dev := fs.Bool("dev", false, "Enable verbose debug logging")
	hooksDir := fs.String("hooksDir", "", "Hooks directory")
	migrationsDir := fs.String("migrationsDir", "", "Migrations directory")
	fs.Usage = printUsage
	_ = fs.Parse(args)

	if *showVersion || *showVersionShort {
		fmt.Printf("microbase %s\n", config.Version)
		return
	}

	cfgPath := *configFile
	if cfgPath == "" {
		cfgPath = *configFileShort
	}
	if cfgPath != "" {
		if _, statErr := os.Stat(cfgPath); statErr != nil {
			fmt.Fprintf(os.Stderr, "config file error (%s): %v\n", cfgPath, statErr)
			os.Exit(1)
		}
	}
	createdCfg, fallbackNote, firstRunErr := config.EnsureFirstRunConfig(cfgPath)
	cfg := config.LoadFrom(cfgPath)
	if *dbURL != "" {
		cfg.DatabaseURL = *dbURL
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if *host != "" {
		cfg.Host = *host
	}
	if *port != "" {
		cfg.Port = *port
	}
	if *httpAddr != "" {
		h, p, err := net.SplitHostPort(*httpAddr)
		if err == nil {
			if h != "" {
				cfg.Host = h
			}
			if p != "" {
				cfg.Port = p
			}
		} else {
			cfg.Port = strings.TrimPrefix(*httpAddr, ":")
		}
	}
	if *origins != "" {
		cfg.Origins = *origins
	}
	if *noUI {
		cfg.DisableAdminUI = true
	}
	if *dev {
		cfg.Dev = true
	}
	if *hooksDir != "" {
		cfg.HooksDir = *hooksDir
	}
	if *migrationsDir != "" {
		cfg.MigrationsDir = *migrationsDir
	}

	logLevel := slog.LevelInfo
	if cfg.Dev {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(middlewares.NewPrettyLogHandler(os.Stdout, logLevel))
	slog.SetDefault(logger)

	if firstRunErr != nil {
		slog.Warn("first-run config auto-create failed", "error", firstRunErr)
	} else if createdCfg != "" {
		slog.Info("created initial microbase.conf with generated JWT_SECRET and ENCRYPTION_KEY", "path", createdCfg)
		if fallbackNote != "" {
			slog.Warn(fallbackNote)
		}
	}
	if cfg.ConfigPath != "" {
		slog.Info("loaded configuration file", "path", cfg.ConfigPath)
	}
	if cfg.ConfigPermWarning != "" {
		slog.Warn(cfg.ConfigPermWarning)
	}

	services.SetEncryptionKey(cfg.EncryptionKey)
	if strings.TrimSpace(cfg.EncryptionKey) == "" {
		slog.Warn("ENCRYPTION_KEY is not set; stored SMTP/S3/OAuth/Webhook/Redis secrets in PostgreSQL are not encrypted at rest")
	}

	ctx := context.Background()

	var pool *pgxpool.Pool
	redisURL := cfg.RedisURL

	if cfg.DatabaseURL != "" {
		var err error
		pool, err = database.Connect(ctx, cfg.DatabaseURL)
		if err != nil {
			slog.Error("postgresql connection failed", "error", err)
			os.Exit(1)
		}
		defer pool.Close()

		// Only load Redis URL from DB when not managed by microbase.conf / REDIS_URL env var.
		if !cfg.RedisManagedByConfig {
			var savedRedis string
			if err := pool.QueryRow(ctx, `SELECT value FROM _settings WHERE key = 'redis_url'`).Scan(&savedRedis); err == nil && savedRedis != "" {
				if dec, decErr := services.DecryptSecret(savedRedis); decErr != nil {
					slog.Error("failed to decrypt saved redis_url", "error", decErr)
				} else {
					redisURL = dec
				}
			}
		}
	} else {
		slog.Warn("DATABASE_URL is not set; running without database")
	}

	cacheStore := cache.NewSwitchableStore(cache.NewStore(ctx, redisURL))
	defer cacheStore.Close()

	var setupOTP string
	if pool != nil && !cfg.DisableAdminUI {
		var superCount int64
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM _superusers`).Scan(&superCount); err == nil && superCount == 0 {
			if otp, err := services.GenerateSetupOTP(ctx, cacheStore); err == nil {
				setupOTP = otp
			}
		}
	}

	if strings.TrimSpace(cfg.JWTSecret) == "" {
		slog.Warn("JWT_SECRET is not set; authentication endpoints will fail until JWT_SECRET is configured")
	} else if len(cfg.JWTSecret) < 32 {
		slog.Warn("JWT_SECRET is shorter than 32 characters; use a strong random secret (e.g. openssl rand -hex 32) in production")
	}

	e := echo.New()
	e.HideBanner = true
	e.IPExtractor = echo.ExtractIPDirect()
	e.Server.ReadHeaderTimeout = 10 * time.Second
	e.Server.IdleTimeout = 120 * time.Second
	routes.Register(e, pool, cacheStore, cfg)

	listenHost := cfg.Host
	if listenHost == "0.0.0.0" {
		listenHost = ""
	}
	addr := listenHost + ":" + cfg.Port
	displayHost := cfg.Host
	if displayHost == "" || displayHost == "0.0.0.0" {
		displayHost = "localhost"
	}
	adminDisplay := fmt.Sprintf("http://%s:%s/_/", displayHost, cfg.Port)
	if cfg.DisableAdminUI {
		adminDisplay = "disabled"
	}

	go func() {
		printStartupBanner(config.Version, fmt.Sprintf("http://%s:%s", displayHost, cfg.Port), adminDisplay, cfg.ConfigPath, setupOTP)
		if err := e.Start(addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	restartCh := make(chan struct{}, 1)
	services.SetRestartHandler(func() {
		select {
		case restartCh <- struct{}{}:
		default:
		}
	})

	shouldRestart := false
	select {
	case <-quit:
		slog.Info("shutting down microbase...")
	case <-restartCh:
		shouldRestart = true
		slog.Info("restarting microbase with updated binary...")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := e.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "error", err)
	}
	if pool != nil {
		pool.Close()
	}
	cacheStore.Close()

	if shouldRestart {
		if err := services.RestartSelf(); err != nil {
			slog.Error("self-restart failed; please restart microbase manually", "error", err)
			os.Exit(1)
		}
		return
	}
	slog.Info("microbase stopped cleanly")
}

func printStartupBanner(version, apiURL, adminURL, configPath, setupOTP string) {
	noColor := strings.TrimSpace(os.Getenv("NO_COLOR")) != ""
	c := func(code, text string) string {
		if noColor {
			return text
		}
		return code + text + "\033[0m"
	}

	fmt.Println()
	fmt.Printf("  %s %s\n", c("\033[1;36m", "Microbase"), c("\033[2m", version))
	fmt.Printf("  ├─ API      : %s\n", c("\033[32m", apiURL))
	fmt.Printf("  ├─ Admin UI : %s\n", c("\033[32m", adminURL))
	fmt.Printf("  ├─ Docs     : %s\n", c("\033[36m", "https://microbase.bornzi.com"))
	if configPath != "" {
		fmt.Printf("  └─ Config   : %s\n", c("\033[2m", configPath))
	} else {
		fmt.Printf("  └─ Config   : %s\n", c("\033[2m", "environment variables"))
	}

	if setupOTP != "" {
		grouped := setupOTP
		if len(setupOTP) == 8 {
			grouped = setupOTP[:4] + " " + setupOTP[4:]
		}
		fmt.Println()
		fmt.Println(c("\033[1;33m", "  ┌──────────────────────────────────────────────────────────┐"))
		fmt.Println(c("\033[1;33m", "  │  FIRST-TIME SUPERUSER SETUP  (expires in 5 minutes)      │"))
		fmt.Println(c("\033[1;33m", "  │                                                          │"))
		fmt.Printf("  %s  %-10s %s\n", c("\033[1;33m", "│"), "Open:", c("\033[1;36m", adminURL))
		fmt.Printf("  %s  %-10s %s  %s\n", c("\033[1;33m", "│"), "Setup OTP:", c("\033[1;32m", grouped), c("\033[2m", "("+setupOTP+")"))
		fmt.Println(c("\033[1;33m", "  └──────────────────────────────────────────────────────────┘"))
	}
	fmt.Println()
}
