package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/techasit5415/microbase/internal/config"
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
  gen types            Generate TypeScript interfaces from PostgreSQL collections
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
      --to <tag>           Update or rollback to a specific release tag (e.g. v0.12.27)
`, config.Version)
}

func main() {
	// Clean up leftover Windows self-update .old binary if present.
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe + ".old")
	}
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "__restart-supervisor" {
		runRestartSupervisor(args[1:])
		return
	}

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
	case "gen":
		runGenCLI(cmdArgs)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage()
		os.Exit(1)
	}
}
