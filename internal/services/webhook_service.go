package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Webhook represents an outbound notification hook (generic HTTP, Discord, Slack, Telegram, or Firebase FCM).
type Webhook struct {
	ID              int64             `json:"id"`
	Provider        string            `json:"provider"`   // "generic", "discord", "fcm", "slack", or "telegram"
	Collection      string            `json:"collection"` // Collection name or "*"
	Event           string            `json:"event"`      // "create", "update", "delete", or "*"
	URL             string            `json:"url"`
	FilterExpr      string            `json:"filter_expr,omitempty"`
	PayloadTemplate string            `json:"payload_template,omitempty"`
	HasToken        bool              `json:"has_token"`
	HasSecret       bool              `json:"has_secret"`
	Headers         map[string]string `json:"headers,omitempty"`
	MaxRetries      int               `json:"max_retries"`
	Enabled         bool              `json:"enabled"`
	LastRunAt       *time.Time        `json:"last_run_at,omitempty"`
	LastStatus      string            `json:"last_status,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
}

// WebhookDeliveryLog stores one outbound webhook delivery attempt for history and replay.
type WebhookDeliveryLog struct {
	ID           int64     `json:"id"`
	WebhookID    int64     `json:"webhook_id"`
	Collection   string    `json:"collection"`
	Event        string    `json:"event"`
	StatusCode   int       `json:"status_code"`
	StatusText   string    `json:"status_text"`
	DurationMs   int64     `json:"duration_ms"`
	RequestBody  string    `json:"request_body"`
	ResponseBody string    `json:"response_body"`
	CreatedAt    time.Time `json:"created_at"`
}

// CreateWebhookInput holds parameters for creating a new webhook.
type CreateWebhookInput struct {
	Provider        string            `json:"provider"`
	Collection      string            `json:"collection"`
	Event           string            `json:"event"`
	URL             string            `json:"url"`
	FilterExpr      string            `json:"filter_expr"`
	PayloadTemplate string            `json:"payload_template"`
	AuthToken       string            `json:"auth_token"`
	Secret          string            `json:"secret"`
	Headers         map[string]string `json:"headers"`
	MaxRetries      int               `json:"max_retries"`
}

// WebhookService manages outbound webhooks with HMAC-SHA256 signing, custom headers, retries, and test delivery.
type WebhookService struct {
	pool   *pgxpool.Pool
	client *http.Client
}

func NewWebhookService(pool *pgxpool.Pool) *WebhookService {
	return &WebhookService{
		pool:   pool,
		client: NewSafeHTTPClient(8 * time.Second),
	}
}

func (s *WebhookService) List(ctx context.Context) ([]Webhook, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, provider, collection, event, url, filter_expr, payload_template, auth_token, secret, headers, max_retries, enabled, last_run_at, last_status, created_at
		FROM _webhooks ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]Webhook, 0)
	for rows.Next() {
		var w Webhook
		var tok, sec string
		var rawHeaders []byte
		if err := rows.Scan(&w.ID, &w.Provider, &w.Collection, &w.Event, &w.URL, &w.FilterExpr, &w.PayloadTemplate, &tok, &sec, &rawHeaders, &w.MaxRetries, &w.Enabled, &w.LastRunAt, &w.LastStatus, &w.CreatedAt); err != nil {
			return nil, err
		}
		w.HasToken = tok != ""
		w.HasSecret = sec != ""
		_ = json.Unmarshal(rawHeaders, &w.Headers)
		list = append(list, w)
	}
	return list, rows.Err()
}

func (s *WebhookService) Create(ctx context.Context, in CreateWebhookInput) (*Webhook, error) {
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	if provider == "" || provider == "webhook" {
		provider = "generic"
	}
	if provider != "generic" && provider != "discord" && provider != "fcm" && provider != "slack" && provider != "telegram" {
		return nil, fmt.Errorf("%w: provider must be generic, discord, slack, telegram, or fcm", ErrInvalidInput)
	}
	col := strings.TrimSpace(in.Collection)
	event := strings.TrimSpace(in.Event)
	targetURL := strings.TrimSpace(in.URL)
	filterExpr := strings.TrimSpace(in.FilterExpr)
	payloadTpl := strings.TrimSpace(in.PayloadTemplate)
	authToken := strings.TrimSpace(in.AuthToken)
	secret := strings.TrimSpace(in.Secret)
	maxRetries := in.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	if maxRetries > 5 {
		maxRetries = 5
	}
	if in.Headers == nil {
		in.Headers = map[string]string{}
	}
	headersJSON, _ := json.Marshal(in.Headers)

	if col == "" || event == "" || (!strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://")) {
		return nil, fmt.Errorf("%w: collection, event, and valid http(s) url required", ErrInvalidInput)
	}

	encToken, encErr := EncryptSecret(authToken)
	if encErr != nil {
		return nil, fmt.Errorf("encrypt webhook auth_token: %w", encErr)
	}
	encSecret, encErr := EncryptSecret(secret)
	if encErr != nil {
		return nil, fmt.Errorf("encrypt webhook secret: %w", encErr)
	}

	var w Webhook
	var tok, sec string
	var rawHeaders []byte
	err := s.pool.QueryRow(ctx, `
		INSERT INTO _webhooks (provider, collection, event, url, filter_expr, payload_template, auth_token, secret, headers, max_retries)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, provider, collection, event, url, filter_expr, payload_template, auth_token, secret, headers, max_retries, enabled, last_run_at, last_status, created_at`,
		provider, col, event, targetURL, filterExpr, payloadTpl, encToken, encSecret, headersJSON, maxRetries,
	).Scan(&w.ID, &w.Provider, &w.Collection, &w.Event, &w.URL, &w.FilterExpr, &w.PayloadTemplate, &tok, &sec, &rawHeaders, &w.MaxRetries, &w.Enabled, &w.LastRunAt, &w.LastStatus, &w.CreatedAt)
	if err != nil {
		return nil, err
	}
	w.HasToken = tok != ""
	w.HasSecret = sec != ""
	_ = json.Unmarshal(rawHeaders, &w.Headers)
	return &w, nil
}

// Update modifies an existing webhook. Blank auth_token / secret preserve existing encrypted values.
func (s *WebhookService) Update(ctx context.Context, id int64, in CreateWebhookInput) (*Webhook, error) {
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	if provider == "" || provider == "webhook" {
		provider = "generic"
	}
	if provider != "generic" && provider != "discord" && provider != "fcm" && provider != "slack" && provider != "telegram" {
		return nil, fmt.Errorf("%w: provider must be generic, discord, slack, telegram, or fcm", ErrInvalidInput)
	}
	col := strings.TrimSpace(in.Collection)
	event := strings.TrimSpace(in.Event)
	targetURL := strings.TrimSpace(in.URL)
	filterExpr := strings.TrimSpace(in.FilterExpr)
	payloadTpl := strings.TrimSpace(in.PayloadTemplate)
	maxRetries := in.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	if maxRetries > 5 {
		maxRetries = 5
	}
	if in.Headers == nil {
		in.Headers = map[string]string{}
	}
	headersJSON, _ := json.Marshal(in.Headers)

	if col == "" || event == "" || (!strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://")) {
		return nil, fmt.Errorf("%w: collection, event, and valid http(s) url required", ErrInvalidInput)
	}

	var curTok, curSec, curURL string
	if err := s.pool.QueryRow(ctx, `SELECT auth_token, secret, url FROM _webhooks WHERE id = $1`, id).Scan(&curTok, &curSec, &curURL); err != nil {
		return nil, ErrRecordNotFound
	}
	if curURL != targetURL {
		curTok, curSec = "", ""
	}
	encToken := curTok
	if strings.TrimSpace(in.AuthToken) != "" {
		var err error
		encToken, err = EncryptSecret(strings.TrimSpace(in.AuthToken))
		if err != nil {
			return nil, fmt.Errorf("encrypt webhook auth_token: %w", err)
		}
	}
	encSecret := curSec
	if strings.TrimSpace(in.Secret) != "" {
		var err error
		encSecret, err = EncryptSecret(strings.TrimSpace(in.Secret))
		if err != nil {
			return nil, fmt.Errorf("encrypt webhook secret: %w", err)
		}
	}

	var w Webhook
	var tok, sec string
	var rawHeaders []byte
	err := s.pool.QueryRow(ctx, `
		UPDATE _webhooks
		SET provider = $2, collection = $3, event = $4, url = $5, filter_expr = $6, payload_template = $7, auth_token = $8, secret = $9, headers = $10, max_retries = $11
		WHERE id = $1
		RETURNING id, provider, collection, event, url, filter_expr, payload_template, auth_token, secret, headers, max_retries, enabled, last_run_at, last_status, created_at`,
		id, provider, col, event, targetURL, filterExpr, payloadTpl, encToken, encSecret, headersJSON, maxRetries,
	).Scan(&w.ID, &w.Provider, &w.Collection, &w.Event, &w.URL, &w.FilterExpr, &w.PayloadTemplate, &tok, &sec, &rawHeaders, &w.MaxRetries, &w.Enabled, &w.LastRunAt, &w.LastStatus, &w.CreatedAt)
	if err != nil {
		return nil, err
	}
	w.HasToken = tok != ""
	w.HasSecret = sec != ""
	_ = json.Unmarshal(rawHeaders, &w.Headers)
	return &w, nil
}

func (s *WebhookService) Toggle(ctx context.Context, id int64, enabled bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE _webhooks SET enabled = $2 WHERE id = $1`, id, enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRecordNotFound
	}
	return nil
}

func (s *WebhookService) Delete(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM _webhooks WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRecordNotFound
	}
	return nil
}

// Test sends an immediate test payload to the webhook and persists last_run_at & last_status.
func (s *WebhookService) Test(ctx context.Context, id int64) (string, error) {
	var provider, col, event, targetURL, payloadTpl, authToken, secret string
	var rawHeaders []byte
	var maxRetries int
	err := s.pool.QueryRow(ctx, `
		SELECT provider, collection, event, url, payload_template, auth_token, secret, headers, max_retries
		FROM _webhooks WHERE id = $1`, id,
	).Scan(&provider, &col, &event, &targetURL, &payloadTpl, &authToken, &secret, &rawHeaders, &maxRetries)
	if err != nil {
		return "", ErrRecordNotFound
	}
	if authToken != "" {
		dec, decErr := DecryptSecret(authToken)
		if decErr != nil {
			return "", fmt.Errorf("decrypt webhook auth_token: %w", decErr)
		}
		authToken = dec
	}
	if secret != "" {
		dec, decErr := DecryptSecret(secret)
		if decErr != nil {
			return "", fmt.Errorf("decrypt webhook secret: %w", decErr)
		}
		secret = dec
	}
	var customHeaders map[string]string
	_ = json.Unmarshal(rawHeaders, &customHeaders)

	sampleRec := map[string]any{
		"id":      "test_webhook_ping",
		"message": "Hello from Microbase Webhook Test!",
		"test":    true,
	}
	body := buildWebhookPayloadWithTemplate(provider, col, "test", payloadTpl, sampleRec)
	return s.deliverRawWithRetry(ctx, id, provider, col, "test", targetURL, authToken, secret, customHeaders, 1, body)
}

// ListLogs returns the latest delivery logs for a webhook.
func (s *WebhookService) ListLogs(ctx context.Context, webhookID int64, limit int) ([]WebhookDeliveryLog, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, webhook_id, collection, event, status_code, status_text, duration_ms, request_body, response_body, created_at
		FROM _webhook_logs WHERE webhook_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`,
		webhookID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]WebhookDeliveryLog, 0)
	for rows.Next() {
		var l WebhookDeliveryLog
		if err := rows.Scan(&l.ID, &l.WebhookID, &l.Collection, &l.Event, &l.StatusCode, &l.StatusText, &l.DurationMs, &l.RequestBody, &l.ResponseBody, &l.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, l)
	}
	return items, rows.Err()
}

// ReplayLog re-sends a previously recorded webhook request body immediately.
func (s *WebhookService) ReplayLog(ctx context.Context, webhookID, logID int64) (string, error) {
	var provider, targetURL, authToken, secret string
	var rawHeaders []byte
	err := s.pool.QueryRow(ctx, `
		SELECT provider, url, auth_token, secret, headers FROM _webhooks WHERE id = $1`, webhookID,
	).Scan(&provider, &targetURL, &authToken, &secret, &rawHeaders)
	if err != nil {
		return "", ErrRecordNotFound
	}
	var col, event, reqBody string
	err = s.pool.QueryRow(ctx, `
		SELECT collection, event, request_body FROM _webhook_logs WHERE id = $1 AND webhook_id = $2`,
		logID, webhookID,
	).Scan(&col, &event, &reqBody)
	if err != nil {
		return "", ErrRecordNotFound
	}
	if authToken != "" {
		if dec, decErr := DecryptSecret(authToken); decErr == nil {
			authToken = dec
		}
	}
	if secret != "" {
		if dec, decErr := DecryptSecret(secret); decErr == nil {
			secret = dec
		}
	}
	var customHeaders map[string]string
	_ = json.Unmarshal(rawHeaders, &customHeaders)
	return s.deliverRawWithRetry(ctx, webhookID, provider, col, event+" (replay)", targetURL, authToken, secret, customHeaders, 1, []byte(reqBody))
}

// ComputeHMACSignature returns "sha256=<hex>" for verifying X-Microbase-Signature.
func ComputeHMACSignature(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// DispatchAsync fires matching enabled webhooks in background goroutines with automatic retries.
func (s *WebhookService) DispatchAsync(collection, event string, record any) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		rows, err := s.pool.Query(ctx, `
			SELECT id, provider, url, filter_expr, payload_template, auth_token, secret, headers, max_retries FROM _webhooks
			WHERE enabled = TRUE
			  AND (collection = $1 OR collection = '*')
			  AND (event = $2 OR event = '*')`,
			collection, event,
		)
		if err != nil {
			return
		}
		defer rows.Close()

		for rows.Next() {
			var id int64
			var provider, targetURL, filterExpr, payloadTpl, authToken, secret string
			var rawHeaders []byte
			var maxRetries int
			if rows.Scan(&id, &provider, &targetURL, &filterExpr, &payloadTpl, &authToken, &secret, &rawHeaders, &maxRetries) != nil {
				continue
			}
			if strings.TrimSpace(filterExpr) != "" && !MatchesWebhookFilter(filterExpr, record) {
				continue
			}
			if authToken != "" {
				if dec, decErr := DecryptSecret(authToken); decErr != nil {
					slog.Error("failed to decrypt webhook auth_token", "id", id, "error", decErr)
					continue
				} else {
					authToken = dec
				}
			}
			if secret != "" {
				if dec, decErr := DecryptSecret(secret); decErr != nil {
					slog.Error("failed to decrypt webhook secret", "id", id, "error", decErr)
					continue
				} else {
					secret = dec
				}
			}
			var customHeaders map[string]string
			_ = json.Unmarshal(rawHeaders, &customHeaders)
			if maxRetries <= 0 {
				maxRetries = 3
			}
			body := buildWebhookPayloadWithTemplate(provider, collection, event, payloadTpl, record)
			go func(wID int64, prov, u, tok, sec string, hdrs map[string]string, retries int, payload []byte) {
				_, _ = s.deliverRawWithRetry(context.Background(), wID, prov, collection, event, u, tok, sec, hdrs, retries, payload)
			}(id, provider, targetURL, authToken, secret, customHeaders, maxRetries, body)
		}
	}()
}

func (s *WebhookService) deliverWithRetry(
	ctx context.Context,
	id int64,
	provider, collection, event, targetURL, authToken, secret string,
	customHeaders map[string]string,
	maxAttempts int,
	record any,
) (string, error) {
	body := buildWebhookPayload(provider, collection, event, record)
	return s.deliverRawWithRetry(ctx, id, provider, collection, event, targetURL, authToken, secret, customHeaders, maxAttempts, body)
}

func (s *WebhookService) deliverRawWithRetry(
	ctx context.Context,
	id int64,
	provider, collection, event, targetURL, authToken, secret string,
	customHeaders map[string]string,
	maxAttempts int,
	body []byte,
) (string, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	backoffs := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second, 5 * time.Second}

	start := time.Now()
	var lastStatus string
	var lastErr error
	var lastStatusCode int
	var lastRespBody string

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			cancel()
			lastErr = err
			lastStatus = "error: " + err.Error()
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "Microbase-Webhook/1.0")
		req.Header.Set("X-Microbase-Event", event)
		req.Header.Set("X-Microbase-Collection", collection)
		if secret != "" {
			req.Header.Set("X-Microbase-Signature", ComputeHMACSignature(body, secret))
		}
		if authToken != "" {
			if strings.HasPrefix(strings.ToLower(authToken), "bearer ") || strings.HasPrefix(strings.ToLower(authToken), "key=") {
				req.Header.Set("Authorization", authToken)
			} else {
				req.Header.Set("Authorization", "Bearer "+authToken)
			}
		}
		for k, v := range customHeaders {
			if strings.TrimSpace(k) != "" {
				req.Header.Set(strings.TrimSpace(k), v)
			}
		}

		resp, err := s.client.Do(req)
		cancel()
		if err != nil {
			lastErr = err
			lastStatusCode = 0
			lastRespBody = err.Error()
			lastStatus = fmt.Sprintf("error (attempt %d/%d): %v", attempt, maxAttempts, err)
		} else {
			rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastStatusCode = resp.StatusCode
			lastRespBody = strings.TrimSpace(string(rawResp))
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				lastErr = nil
				lastStatus = fmt.Sprintf("ok (HTTP %d)", resp.StatusCode)
				break
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			lastStatus = fmt.Sprintf("error (HTTP %d, attempt %d/%d)", resp.StatusCode, attempt, maxAttempts)
			// Do not retry 4xx client errors
			if resp.StatusCode < 500 {
				break
			}
		}

		if attempt < maxAttempts {
			delay := backoffs[min(attempt-1, len(backoffs)-1)]
			time.Sleep(delay)
		}
	}

	durationMs := time.Since(start).Milliseconds()
	if lastErr != nil {
		slog.Warn("webhook delivery failed", "id", id, "provider", provider, "url", targetURL, "status", lastStatus)
	}
	if len(lastStatus) > 250 {
		lastStatus = lastStatus[:250]
	}
	reqStr := string(body)
	if len(reqStr) > 8192 {
		reqStr = reqStr[:8192]
	}
	if len(lastRespBody) > 4096 {
		lastRespBody = lastRespBody[:4096]
	}

	_, _ = s.pool.Exec(context.Background(),
		`UPDATE _webhooks SET last_run_at = NOW(), last_status = $2 WHERE id = $1`,
		id, lastStatus,
	)
	_, _ = s.pool.Exec(context.Background(), `
		INSERT INTO _webhook_logs (webhook_id, collection, event, status_code, status_text, duration_ms, request_body, response_body)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, collection, event, lastStatusCode, lastStatus, durationMs, reqStr, lastRespBody,
	)
	// Keep latest 100 logs per webhook
	_, _ = s.pool.Exec(context.Background(), `
		DELETE FROM _webhook_logs WHERE webhook_id = $1 AND id NOT IN (
			SELECT id FROM _webhook_logs WHERE webhook_id = $1 ORDER BY created_at DESC, id DESC LIMIT 100
		)`, id)

	return lastStatus, lastErr
}

var tplVarRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.]+)\s*\}\}`)

func recordToMap(record any) map[string]any {
	if m, ok := record.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m == nil {
		return map[string]any{}
	}
	return m
}

func renderPayloadTemplate(tpl, collection, event string, record any) []byte {
	recMap := recordToMap(record)
	nowStr := time.Now().UTC().Format(time.RFC3339)
	rendered := tplVarRe.ReplaceAllStringFunc(tpl, func(match string) string {
		sub := tplVarRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		key := sub[1]
		var val any
		switch {
		case key == "collection":
			val = collection
		case key == "event":
			val = event
		case key == "timestamp":
			val = nowStr
		case strings.HasPrefix(key, "record."):
			field := strings.TrimPrefix(key, "record.")
			val = recMap[field]
		default:
			val = recMap[key]
		}
		if val == nil {
			return ""
		}
		// Escape for safe insertion inside JSON string literals.
		s := fmt.Sprint(val)
		b, _ := json.Marshal(s)
		if len(b) >= 2 {
			return string(b[1 : len(b)-1])
		}
		return s
	})
	return []byte(rendered)
}

// MatchesWebhookFilter evaluates a lightweight PocketBase-style filter condition (&&, ||, =, ==, !=, ~, !~, >, >=, <, <=)
// against an in-memory record map.
func MatchesWebhookFilter(expr string, record any) bool {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true
	}
	rec := recordToMap(record)
	for _, orBranch := range strings.Split(expr, "||") {
		andOK := true
		for _, part := range strings.Split(orBranch, "&&") {
			if !evalSimpleRecordCond(strings.TrimSpace(part), rec) {
				andOK = false
				break
			}
		}
		if andOK {
			return true
		}
	}
	return false
}

func evalSimpleRecordCond(cond string, rec map[string]any) bool {
	cond = strings.Trim(strings.TrimSpace(cond), "()")
	if cond == "" {
		return true
	}
	ops := []string{"!=", ">=", "<=", "!~", "==", "=", "~", ">", "<"}
	for _, op := range ops {
		idx := strings.Index(cond, op)
		if idx <= 0 {
			continue
		}
		left := strings.TrimSpace(cond[:idx])
		right := strings.TrimSpace(cond[idx+len(op):])
		right = strings.Trim(right, `"'`)
		val, exists := rec[left]
		valStr := ""
		if exists && val != nil {
			valStr = fmt.Sprint(val)
		}
		switch op {
		case "=", "==":
			return valStr == right
		case "!=":
			return valStr != right
		case "~":
			return strings.Contains(strings.ToLower(valStr), strings.ToLower(right))
		case "!~":
			return !strings.Contains(strings.ToLower(valStr), strings.ToLower(right))
		case ">", ">=", "<", "<=":
			lv, err1 := strconv.ParseFloat(valStr, 64)
			rv, err2 := strconv.ParseFloat(right, 64)
			if err1 == nil && err2 == nil {
				switch op {
				case ">":
					return lv > rv
				case ">=":
					return lv >= rv
				case "<":
					return lv < rv
				case "<=":
					return lv <= rv
				}
			}
			switch op {
			case ">":
				return valStr > right
			case ">=":
				return valStr >= right
			case "<":
				return valStr < right
			case "<=":
				return valStr <= right
			}
		}
	}
	return false
}

func buildWebhookPayload(provider, collection, event string, record any) []byte {
	return buildWebhookPayloadWithTemplate(provider, collection, event, "", record)
}

func buildWebhookPayloadWithTemplate(provider, collection, event, payloadTemplate string, record any) []byte {
	if strings.TrimSpace(payloadTemplate) != "" {
		return renderPayloadTemplate(payloadTemplate, collection, event, record)
	}

	prettyRecord, _ := json.MarshalIndent(record, "", "  ")
	recStr := string(prettyRecord)
	if len(recStr) > 1500 {
		recStr = recStr[:1500] + "..."
	}

	switch provider {
	case "discord":
		color := 5763719 // green for create/test
		if event == "update" {
			color = 16776960 // yellow
		} else if event == "delete" {
			color = 15548997 // red
		}
		b, _ := json.Marshal(map[string]any{
			"username": "Microbase",
			"embeds": []map[string]any{
				{
					"title":       fmt.Sprintf("[%s] %s", strings.ToUpper(event), collection),
					"description": fmt.Sprintf("```json\n%s\n```", recStr),
					"color":       color,
					"timestamp":   time.Now().UTC().Format(time.RFC3339),
				},
			},
		})
		return b

	case "slack":
		b, _ := json.Marshal(map[string]any{
			"text": fmt.Sprintf("*[%s]* `%s`\n```%s```", strings.ToUpper(event), collection, recStr),
		})
		return b

	case "telegram":
		b, _ := json.Marshal(map[string]any{
			"text":       fmt.Sprintf("<b>[%s]</b> <code>%s</code>\n<pre>%s</pre>", html.EscapeString(strings.ToUpper(event)), html.EscapeString(collection), html.EscapeString(recStr)),
			"parse_mode": "HTML",
		})
		return b

	case "fcm":
		b, _ := json.Marshal(map[string]any{
			"message": map[string]any{
				"topic": collection,
				"notification": map[string]any{
					"title": fmt.Sprintf("Microbase: %s on %s", event, collection),
					"body":  recStr,
				},
				"data": map[string]any{
					"event":      event,
					"collection": collection,
				},
			},
		})
		return b

	default:
		b, _ := json.Marshal(map[string]any{
			"event":      event,
			"collection": collection,
			"record":     record,
			"timestamp":  time.Now().UTC(),
		})
		return b
	}
}
