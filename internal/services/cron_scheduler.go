package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/techasit5415/microbase/internal/config"
)

// CronJob represents a scheduled job (built-in or user-defined).
type CronJob struct {
	ID          string            `json:"id"`
	Expression  string            `json:"expression"`
	Kind        string            `json:"kind"` // "system" | "http" | "sql" | "email"
	Target      string            `json:"target,omitempty"`
	Method      string            `json:"method,omitempty"`
	Payload     string            `json:"payload,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	AuthToken   string            `json:"auth_token,omitempty"`
	HasToken    bool              `json:"has_token,omitempty"`
	Description string            `json:"description"`
	Enabled     bool              `json:"enabled"`
	IsSystem    bool              `json:"is_system"`
	MaxBackups  int               `json:"max_backups,omitempty"`
	LastRunAt   *time.Time        `json:"last_run_at,omitempty"`
	LastStatus  string            `json:"last_status,omitempty"`
}

// CronRunLog stores one execution history record for a cron job.
type CronRunLog struct {
	ID         int64     `json:"id"`
	CronID     string    `json:"cron_id"`
	Status     string    `json:"status"`
	DurationMs int64     `json:"duration_ms"`
	Success    bool      `json:"success"`
	CreatedAt  time.Time `json:"created_at"`
}

// ValidateCronExpr validates a standard 5-field cron expression (min hour dom month dow).
func ValidateCronExpr(expr string) error {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return fmt.Errorf("cron expression must have 5 fields (minute hour day month weekday)")
	}
	limits := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range fields {
		if _, err := matchCronField(f, limits[i][0], limits[i][0], limits[i][1]); err != nil {
			return fmt.Errorf("invalid cron field #%d (%q): %w", i+1, f, err)
		}
	}
	return nil
}

// CronMatches returns true if the given 5-field cron expression matches time t.
func CronMatches(expr string, t time.Time) bool {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return false
	}
	vals := []int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), int(t.Weekday())}
	limits := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i := 0; i < 5; i++ {
		ok, err := matchCronField(fields[i], vals[i], limits[i][0], limits[i][1])
		if err != nil || !ok {
			// Also allow Sunday as 7
			if i == 4 && vals[i] == 0 {
				ok7, err7 := matchCronField(fields[i], 7, 0, 7)
				if err7 == nil && ok7 {
					continue
				}
			}
			return false
		}
	}
	return true
}

func matchCronField(field string, val, minVal, maxVal int) (bool, error) {
	matched := false
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return false, fmt.Errorf("empty segment")
		}
		step := 1
		hasStep := strings.Contains(part, "/")
		if strings.Contains(part, "/") {
			sp := strings.Split(part, "/")
			if len(sp) != 2 {
				return false, fmt.Errorf("invalid step %q", part)
			}
			n, err := strconv.Atoi(sp[1])
			if err != nil || n <= 0 {
				return false, fmt.Errorf("invalid step number %q", sp[1])
			}
			step = n
			part = sp[0]
		}
		if part == "*" {
			if (val-minVal)%step == 0 {
				matched = true
			}
			continue
		}
		if strings.Contains(part, "-") {
			rp := strings.Split(part, "-")
			if len(rp) != 2 {
				return false, fmt.Errorf("invalid range %q", part)
			}
			lo, err1 := strconv.Atoi(rp[0])
			hi, err2 := strconv.Atoi(rp[1])
			if err1 != nil || err2 != nil || lo < minVal || hi > maxVal || lo > hi {
				return false, fmt.Errorf("range out of bounds %q", part)
			}
			if val >= lo && val <= hi && (val-lo)%step == 0 {
				matched = true
			}
			continue
		}
		num, err := strconv.Atoi(part)
		if err != nil || num < minVal || num > maxVal {
			return false, fmt.Errorf("value out of bounds %q", part)
		}
		if val == num || (hasStep && val >= num && (val-num)%step == 0) {
			matched = true
		}
	}
	return matched, nil
}

// RecordCronRun persists last_run_at/last_status on _crons and appends a row to _cron_logs (keeping latest 50 per job).
func RecordCronRun(pool *pgxpool.Pool, cronID, status string, durationMs int64, success bool) {
	if pool == nil {
		return
	}
	if len(status) > 250 {
		status = status[:250]
	}
	ctx := context.Background()
	_, _ = pool.Exec(ctx, `UPDATE _crons SET last_run_at = NOW(), last_status = $2 WHERE id = $1`, cronID, status)
	_, _ = pool.Exec(ctx, `INSERT INTO _cron_logs (cron_id, status, duration_ms, success) VALUES ($1, $2, $3, $4)`, cronID, status, durationMs, success)
	_, _ = pool.Exec(ctx, `
		DELETE FROM _cron_logs WHERE cron_id = $1 AND id NOT IN (
			SELECT id FROM _cron_logs WHERE cron_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50
		)`, cronID)
}

// ListCronLogs returns the latest execution history entries for a cron job.
func ListCronLogs(ctx context.Context, pool *pgxpool.Pool, cronID string, limit int) ([]CronRunLog, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := pool.Query(ctx, `
		SELECT id, cron_id, status, duration_ms, success, created_at
		FROM _cron_logs WHERE cron_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`,
		cronID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]CronRunLog, 0)
	for rows.Next() {
		var l CronRunLog
		if err := rows.Scan(&l.ID, &l.CronID, &l.Status, &l.DurationMs, &l.Success, &l.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, l)
	}
	return items, rows.Err()
}

// PruneOldBackups deletes older microbase_*.sql snapshots beyond maxKeep (newest kept).
func PruneOldBackups(backupDir string, maxKeep int) int {
	if maxKeep <= 0 || backupDir == "" {
		return 0
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return 0
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "microbase_") && (strings.HasSuffix(strings.ToLower(name), ".sql") || strings.HasSuffix(strings.ToLower(name), ".dump")) {
			files = append(files, name)
		}
	}
	if len(files) <= maxKeep {
		return 0
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	removed := 0
	for _, name := range files[maxKeep:] {
		if os.Remove(filepath.Join(backupDir, name)) == nil {
			removed++
		}
	}
	return removed
}

// ExecuteCustomCron runs a custom HTTP, SQL, or Email cron job and persists last_run_at, last_status & _cron_logs.
func ExecuteCustomCron(ctx context.Context, pool *pgxpool.Pool, job CronJob, appCfg ...*config.Config) (string, error) {
	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var cfg *config.Config
	if len(appCfg) > 0 {
		cfg = appCfg[0]
	}

	var statusMsg string
	var runErr error

	switch strings.ToLower(job.Kind) {
	case "sql":
		tag, err := pool.Exec(runCtx, job.Target)
		if err != nil {
			runErr = err
			statusMsg = "error: " + err.Error()
		} else {
			statusMsg = fmt.Sprintf("ok (%d rows affected)", tag.RowsAffected())
		}
	case "http":
		method := strings.ToUpper(strings.TrimSpace(job.Method))
		if method == "" {
			method = http.MethodPost
		}
		var bodyReader io.Reader
		if strings.TrimSpace(job.Payload) != "" && method != http.MethodGet && method != http.MethodHead {
			bodyReader = bytes.NewBufferString(job.Payload)
		}
		req, err := http.NewRequestWithContext(runCtx, method, job.Target, bodyReader)
		if err != nil {
			runErr = err
			statusMsg = "error: " + err.Error()
		} else {
			if bodyReader != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("User-Agent", "Microbase-Cron/1.0")
			if tok := strings.TrimSpace(job.AuthToken); tok != "" {
				if dec, decErr := DecryptSecret(tok); decErr == nil {
					tok = dec
				}
				if strings.HasPrefix(strings.ToLower(tok), "bearer ") || strings.HasPrefix(strings.ToLower(tok), "basic ") {
					req.Header.Set("Authorization", tok)
				} else {
					req.Header.Set("Authorization", "Bearer "+tok)
				}
			}
			for k, v := range job.Headers {
				k = strings.TrimSpace(k)
				if k != "" && !strings.ContainsAny(k+v, "\r\n") {
					req.Header.Set(k, v)
				}
			}
			resp, err := NewSafeHTTPClient(15 * time.Second).Do(req)
			if err != nil {
				runErr = err
				statusMsg = "error: " + err.Error()
			} else {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				if resp.StatusCode >= 400 {
					runErr = fmt.Errorf("HTTP %d", resp.StatusCode)
					statusMsg = fmt.Sprintf("error: HTTP %d", resp.StatusCode)
				} else {
					statusMsg = fmt.Sprintf("ok (HTTP %d)", resp.StatusCode)
				}
			}
		}
	case "email":
		err := sendCronEmail(runCtx, pool, cfg, job)
		if err != nil {
			runErr = err
			statusMsg = "error: " + err.Error()
		} else {
			statusMsg = fmt.Sprintf("ok (emailed %s)", job.Target)
		}
	default:
		runErr = fmt.Errorf("unsupported cron kind %q", job.Kind)
		statusMsg = "error: " + runErr.Error()
	}

	RecordCronRun(pool, job.ID, statusMsg, time.Since(start).Milliseconds(), runErr == nil)
	return statusMsg, runErr
}

type cronMailSettings struct {
	Enabled       bool   `json:"enabled"`
	Host          string `json:"host"`
	Port          int    `json:"port"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	SenderName    string `json:"sender_name"`
	SenderAddress string `json:"sender_address"`
}

func sendCronEmail(ctx context.Context, pool *pgxpool.Pool, appCfg *config.Config, job CronJob) error {
	var mc cronMailSettings
	if appCfg != nil && appCfg.SMTP.Managed {
		mc = cronMailSettings{
			Enabled:       appCfg.SMTP.Enabled,
			Host:          appCfg.SMTP.Host,
			Port:          appCfg.SMTP.Port,
			Username:      appCfg.SMTP.Username,
			Password:      appCfg.SMTP.Password,
			SenderName:    appCfg.SMTP.SenderName,
			SenderAddress: appCfg.SMTP.SenderAddress,
		}
	} else if pool != nil {
		var raw string
		_ = pool.QueryRow(ctx, `SELECT value FROM _settings WHERE key = 'mail_config'`).Scan(&raw)
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &mc)
		}
		if mc.Password != "" {
			if dec, err := DecryptSecret(mc.Password); err == nil {
				mc.Password = dec
			}
		}
	}

	recipients := make([]string, 0)
	for _, r := range strings.Split(job.Target, ",") {
		r = strings.TrimSpace(r)
		if r != "" && !strings.ContainsAny(r, "\r\n") && strings.Contains(r, "@") {
			recipients = append(recipients, r)
		}
	}
	if len(recipients) == 0 {
		return fmt.Errorf("at least one valid recipient email is required")
	}

	subject := strings.TrimSpace(job.Description)
	if subject == "" {
		subject = "Microbase Scheduled Notification: " + job.ID
	}
	body := job.Payload
	var parsed struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	}
	if strings.HasPrefix(strings.TrimSpace(job.Payload), "{") && json.Unmarshal([]byte(job.Payload), &parsed) == nil {
		if strings.TrimSpace(parsed.Subject) != "" {
			subject = strings.TrimSpace(parsed.Subject)
		}
		if parsed.Body != "" {
			body = parsed.Body
		}
	}
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)

	if !mc.Enabled || strings.TrimSpace(mc.Host) == "" {
		slog.Info("cron email logged (SMTP disabled)", "id", job.ID, "to", strings.Join(recipients, ","), "subject", subject)
		return nil
	}
	if mc.Port <= 0 {
		mc.Port = 587
	}
	from := strings.TrimSpace(mc.SenderAddress)
	if from == "" {
		from = mc.Username
	}
	senderName := strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(mc.SenderName))
	fromHeader := from
	if senderName != "" {
		fromHeader = fmt.Sprintf("%s <%s>", senderName, from)
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n",
		fromHeader, strings.Join(recipients, ", "), subject, body)
	var auth smtp.Auth
	if mc.Username != "" {
		auth = smtp.PlainAuth("", mc.Username, mc.Password, mc.Host)
	}
	return smtp.SendMail(fmt.Sprintf("%s:%d", mc.Host, mc.Port), auth, from, recipients, []byte(msg))
}

// CronSchedulerOption configures optional built-in system cron behaviors.
type CronSchedulerOption func(*cronSchedulerConfig)

type cronSchedulerConfig struct {
	backupDir   string
	databaseURL string
	appCfg      *config.Config
}

// WithAutoBackup enables the built-in __mbAutoBackup__ scheduled job (0 2 * * *).
func WithAutoBackup(backupDir, databaseURL string) CronSchedulerOption {
	return func(c *cronSchedulerConfig) {
		c.backupDir = backupDir
		c.databaseURL = databaseURL
	}
}

// WithCronAppConfig passes runtime config (e.g. Config-First SMTP settings) into scheduled cron executions.
func WithCronAppConfig(cfg *config.Config) CronSchedulerOption {
	return func(c *cronSchedulerConfig) {
		c.appCfg = cfg
	}
}

// RunLogsPrune deletes _logs older than 7 days (built-in __mbLogsPrune__ job).
func RunLogsPrune(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx, `DELETE FROM _logs WHERE created_at < NOW() - INTERVAL '7 days'`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// BuildPGToolCommand builds a pg_dump/psql exec.Cmd passing PostgreSQL credentials via PG* environment
// variables instead of CLI arguments so database passwords are never exposed in process listings.
func BuildPGToolCommand(ctx context.Context, binPath, databaseURL string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binPath, args...)
	env := os.Environ()
	if u, err := url.Parse(strings.TrimSpace(databaseURL)); err == nil {
		if host := u.Hostname(); host != "" {
			env = append(env, "PGHOST="+host)
		}
		port := u.Port()
		if port == "" {
			port = "5432"
		}
		env = append(env, "PGPORT="+port)
		if u.User != nil {
			if user := u.User.Username(); user != "" {
				env = append(env, "PGUSER="+user)
			}
			if pass, ok := u.User.Password(); ok && pass != "" {
				env = append(env, "PGPASSWORD="+pass)
			}
		}
		if dbName := strings.TrimLeft(u.Path, "/"); dbName != "" {
			env = append(env, "PGDATABASE="+dbName)
		}
		if sslmode := u.Query().Get("sslmode"); sslmode != "" {
			env = append(env, "PGSSLMODE="+sslmode)
		}
	}
	cmd.Env = env
	return cmd
}

// CreateSQLBackup creates a timestamped PostgreSQL .sql snapshot via pg_dump.
func CreateSQLBackup(ctx context.Context, databaseURL, backupDir string) (string, int64, error) {
	if databaseURL == "" {
		return "", 0, fmt.Errorf("DATABASE_URL is not configured")
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", 0, fmt.Errorf("failed to create backup dir: %w", err)
	}
	pgDumpBin, err := FindPostgresTool("pg_dump")
	if err != nil {
		return "", 0, err
	}
	name := fmt.Sprintf("microbase_%s.dump", time.Now().Format("20060102_150405"))
	outPath := filepath.Join(backupDir, name)
	cmd := BuildPGToolCommand(ctx, pgDumpBin, databaseURL, "--format=custom", "--schema=public", "--no-owner", "--no-privileges", "-f", outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(outPath)
		return "", 0, fmt.Errorf("pg_dump failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	_ = os.Chmod(outPath, 0o600)
	info, _ := os.Stat(outPath)
	size := int64(0)
	if info != nil {
		size = info.Size()
	}
	return name, size, nil
}

func postgresToolPatterns(goos, name string) []string {
	if goos == "windows" {
		exe := name + ".exe"
		return []string{
			`C:\Program Files\PostgreSQL\*\bin\` + exe,
			`C:\Program Files (x86)\PostgreSQL\*\bin\` + exe,
		}
	}
	return []string{
		"/opt/homebrew/opt/postgresql@*/bin/" + name,
		"/usr/local/opt/postgresql@*/bin/" + name,
		"/usr/lib/postgresql/*/bin/" + name,
	}
}

// FindPostgresTool locates pg_dump or psql on PATH, with automatic fallback to standard
// Windows ("C:\Program Files\PostgreSQL\*\bin"), macOS Homebrew, and Linux locations.
func FindPostgresTool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	var matches []string
	for _, pat := range postgresToolPatterns(runtime.GOOS, name) {
		if found, err := filepath.Glob(pat); err == nil {
			matches = append(matches, found...)
		}
	}
	if len(matches) > 0 {
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		return matches[0], nil
	}
	return "", fmt.Errorf("%q executable not found in PATH (install PostgreSQL client tools or add PostgreSQL bin folder to PATH)", name)
}

// StartCronScheduler launches a background goroutine that ticks every minute and runs matching built-in & custom crons.
func StartCronScheduler(pool *pgxpool.Pool, opts ...CronSchedulerOption) {
	if pool == nil {
		return
	}
	cfg := cronSchedulerConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	go func() {
		// Align to next minute boundary.
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute)
		time.Sleep(time.Until(next))
		runDueCrons(pool, next, cfg)

		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for tick := range ticker.C {
			runDueCrons(pool, tick, cfg)
		}
	}()
	slog.Info("cron scheduler started")
}

func runDueCrons(pool *pgxpool.Pool, now time.Time, cfgs ...cronSchedulerConfig) {
	var cfg cronSchedulerConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := pool.Query(ctx, `SELECT id, expression, kind, target, method, payload, headers, auth_token, description, enabled, max_backups FROM _crons WHERE enabled = TRUE`)
	if err != nil {
		return
	}
	defer rows.Close()

	var due []CronJob
	for rows.Next() {
		var j CronJob
		var rawHeaders []byte
		if err := rows.Scan(&j.ID, &j.Expression, &j.Kind, &j.Target, &j.Method, &j.Payload, &rawHeaders, &j.AuthToken, &j.Description, &j.Enabled, &j.MaxBackups); err == nil {
			_ = json.Unmarshal(rawHeaders, &j.Headers)
			if CronMatches(j.Expression, now) {
				due = append(due, j)
			}
		}
	}

	for _, job := range due {
		go func(j CronJob) {
			switch j.ID {
			case "__mbLogsPrune__":
				start := time.Now()
				runCtx, runCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer runCancel()
				pruned, err := RunLogsPrune(runCtx, pool)
				if err != nil {
					RecordCronRun(pool, j.ID, "error: "+err.Error(), time.Since(start).Milliseconds(), false)
					slog.Warn("system cron failed", "id", j.ID, "error", err)
				} else {
					msg := fmt.Sprintf("ok (pruned %d rows)", pruned)
					RecordCronRun(pool, j.ID, msg, time.Since(start).Milliseconds(), true)
					slog.Info("system cron executed", "id", j.ID, "result", msg)
				}
			case "__mbAutoBackup__":
				if cfg.databaseURL == "" || cfg.backupDir == "" {
					return
				}
				start := time.Now()
				runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer runCancel()
				name, size, err := CreateSQLBackup(runCtx, cfg.databaseURL, cfg.backupDir)
				if err != nil {
					RecordCronRun(pool, j.ID, "error: "+err.Error(), time.Since(start).Milliseconds(), false)
					slog.Warn("system cron failed", "id", j.ID, "error", err)
				} else {
					removed := PruneOldBackups(cfg.backupDir, j.MaxBackups)
					msg := fmt.Sprintf("ok (%s, %d bytes, pruned %d old)", name, size, removed)
					RecordCronRun(pool, j.ID, msg, time.Since(start).Milliseconds(), true)
					slog.Info("system cron executed", "id", j.ID, "result", msg)
				}
			default:
				msg, err := ExecuteCustomCron(context.Background(), pool, j, cfg.appCfg)
				if err != nil {
					slog.Warn("cron job failed", "id", j.ID, "kind", j.Kind, "error", err)
				} else {
					slog.Info("cron job executed", "id", j.ID, "kind", j.Kind, "result", msg)
				}
			}
		}(job)
	}
}
