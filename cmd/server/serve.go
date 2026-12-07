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
	e.Server.ReadTimeout = 60 * time.Second
	e.Server.MaxHeaderBytes = 1 << 20 // 1 MiB header limit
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
