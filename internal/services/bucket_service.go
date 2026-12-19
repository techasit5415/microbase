package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	bucketNameRe          = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)
	ErrBucketNotFound     = errors.New("storage bucket not found")
	ErrBucketPolicyDenied = errors.New("storage bucket policy violation")
)

const hardBucketMaxBytes int64 = 100 << 20 // 100 MiB hard safety ceiling

// StorageBucket represents a Supabase-style storage bucket configuration.
type StorageBucket struct {
	Name             string            `json:"name"`
	Public           bool              `json:"public"`
	MaxFileSize      int64             `json:"max_file_size"`
	AllowedMimeTypes []string          `json:"allowed_mime_types"`
	APIRules         map[string]string `json:"api_rules,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
}

// BucketService manages _storage_buckets metadata and policy enforcement.
type BucketService struct {
	pool *pgxpool.Pool
}

func NewBucketService(pool *pgxpool.Pool) *BucketService {
	return &BucketService{pool: pool}
}

// ValidateBucketObjectKey normalizes and prevents path traversal in bucket object keys.
func ValidateBucketObjectKey(raw string) (string, error) {
	cleaned := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	cleaned = strings.TrimLeft(cleaned, "/")
	if cleaned == "" || strings.Contains(cleaned, "..") || strings.ContainsRune(cleaned, 0) {
		return "", fmt.Errorf("%w: invalid object key", ErrInvalidInput)
	}
	norm := path.Clean("/" + cleaned)
	norm = strings.TrimPrefix(norm, "/")
	if norm == "" || norm == "." || strings.HasPrefix(norm, "..") {
		return "", fmt.Errorf("%w: invalid object key", ErrInvalidInput)
	}
	return norm, nil
}

// CheckBucketMIME verifies detected MIME type against the bucket's allowlist (empty = any allowed).
func CheckBucketMIME(allowed []string, detectedMIME string) error {
	if len(allowed) == 0 {
		return nil
	}
	base := strings.ToLower(strings.TrimSpace(strings.Split(detectedMIME, ";")[0]))
	for _, pat := range allowed {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			continue
		}
		if p == "*" || p == "*/*" || p == base {
			return nil
		}
		if strings.HasSuffix(p, "/*") && strings.HasPrefix(base, strings.TrimSuffix(p, "*")) {
			return nil
		}
	}
	return fmt.Errorf("%w: mime type %q is not allowed in this bucket", ErrBucketPolicyDenied, base)
}

func (s *BucketService) List(ctx context.Context) ([]StorageBucket, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, public, max_file_size, allowed_mime_types, api_rules, created_at
		FROM _storage_buckets ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]StorageBucket, 0)
	for rows.Next() {
		var b StorageBucket
		var rawMimes, rawRules []byte
		if err := rows.Scan(&b.Name, &b.Public, &b.MaxFileSize, &rawMimes, &rawRules, &b.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(rawMimes, &b.AllowedMimeTypes)
		_ = json.Unmarshal(rawRules, &b.APIRules)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *BucketService) Get(ctx context.Context, name string) (*StorageBucket, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	var b StorageBucket
	var rawMimes, rawRules []byte
	err := s.pool.QueryRow(ctx, `
		SELECT name, public, max_file_size, allowed_mime_types, api_rules, created_at
		FROM _storage_buckets WHERE name = $1`, name,
	).Scan(&b.Name, &b.Public, &b.MaxFileSize, &rawMimes, &rawRules, &b.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBucketNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(rawMimes, &b.AllowedMimeTypes)
	_ = json.Unmarshal(rawRules, &b.APIRules)
	return &b, nil
}

func (s *BucketService) Upsert(ctx context.Context, b StorageBucket) (*StorageBucket, error) {
	b.Name = strings.ToLower(strings.TrimSpace(b.Name))
	if !bucketNameRe.MatchString(b.Name) {
		return nil, fmt.Errorf("%w: invalid bucket name (use lowercase a-z, 0-9, _, -)", ErrInvalidInput)
	}
	if b.MaxFileSize <= 0 {
		b.MaxFileSize = 20 << 20
	}
	if b.MaxFileSize > hardBucketMaxBytes {
		b.MaxFileSize = hardBucketMaxBytes
	}
	if b.AllowedMimeTypes == nil {
		b.AllowedMimeTypes = []string{}
	}
	if b.APIRules == nil {
		b.APIRules = map[string]string{}
	}
	mimesJSON, _ := json.Marshal(b.AllowedMimeTypes)
	rulesJSON, _ := json.Marshal(b.APIRules)

	err := s.pool.QueryRow(ctx, `
		INSERT INTO _storage_buckets (name, public, max_file_size, allowed_mime_types, api_rules)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (name) DO UPDATE SET
			public = EXCLUDED.public,
			max_file_size = EXCLUDED.max_file_size,
			allowed_mime_types = EXCLUDED.allowed_mime_types,
			api_rules = EXCLUDED.api_rules
		RETURNING created_at`,
		b.Name, b.Public, b.MaxFileSize, mimesJSON, rulesJSON,
	).Scan(&b.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (s *BucketService) Delete(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM _storage_buckets WHERE name = $1`, strings.ToLower(strings.TrimSpace(name)))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrBucketNotFound
	}
	return nil
}
