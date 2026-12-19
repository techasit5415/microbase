package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/database"
	"github.com/techasit5415/microbase/internal/services"
)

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
		INSERT INTO _superusers (id, email, password_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT (email) DO UPDATE SET password_hash = EXCLUDED.password_hash, updated_at = NOW()`,
		services.GenerateFromPattern("[a-z0-9]{15}"), email, hash,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "superuser upsert failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Superuser %q upserted successfully.\n", email)
}

func runGenCLI(args []string) {
	if len(args) == 0 || args[0] != "types" {
		fmt.Fprintln(os.Stderr, "Usage: microbase gen types [--config microbase.conf] [--db url]")
		os.Exit(1)
	}
	fs := flag.NewFlagSet("gen types", flag.ExitOnError)
	configPath := fs.String("config", "", "Path to microbase.conf")
	configPathShort := fs.String("c", "", "Path to microbase.conf")
	dbURL := fs.String("db", "", "PostgreSQL DATABASE_URL")
	_ = fs.Parse(args[1:])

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

	colSvc := services.NewCollectionService(pool, nil)
	cols, err := colSvc.List(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "list collections failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(services.GenerateTypeScriptTypes(cols))
}
