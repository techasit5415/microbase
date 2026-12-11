package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const APIKeyPrefix = "mbk_"

var validAPIKeyActions = map[string]bool{
	"list":   true,
	"view":   true,
	"create": true,
	"update": true,
	"delete": true,
	"*":      true,
}

type APIKey struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	KeyPrefix   string              `json:"key_prefix"`
	Permissions map[string][]string `json:"permissions"`
	Enabled     bool                `json:"enabled"`
	ExpiresAt   *time.Time          `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time          `json:"last_used_at,omitempty"`
	CreatedAt   time.Time           `json:"created_at"`
	UpdatedAt   time.Time           `json:"updated_at"`
}

type CreateAPIKeyRequest struct {
	Name        string              `json:"name"`
	Permissions map[string][]string `json:"permissions"`
	ExpiresAt   *time.Time          `json:"expires_at,omitempty"`
}

type UpdateAPIKeyRequest struct {
	Name        *string             `json:"name,omitempty"`
	Permissions map[string][]string `json:"permissions,omitempty"`
	Enabled     *bool               `json:"enabled,omitempty"`
	ExpiresAt   *time.Time          `json:"expires_at,omitempty"`
}

type APIKeyService struct {
	pool *pgxpool.Pool
}

func NewAPIKeyService(pool *pgxpool.Pool) *APIKeyService {
	return &APIKeyService{pool: pool}
}

func hashAPIKey(rawKey string) string {
	sum := sha256.Sum256([]byte(rawKey))
	return hex.EncodeToString(sum[:])
}

func generateRandomAPIKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return APIKeyPrefix + hex.EncodeToString(b), nil
}

func generateAPIKeyID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "ak_" + hex.EncodeToString(b), nil
}

func normalizePermissions(perms map[string][]string) (map[string][]string, error) {
	if len(perms) == 0 {
		return nil, errors.New("permissions must specify at least one collection")
	}
	out := make(map[string][]string, len(perms))
	for col, actions := range perms {
		col = strings.TrimSpace(col)
		if col == "" {
			return nil, errors.New("collection name in permissions cannot be empty")
		}
		if strings.HasPrefix(col, "_") {
			return nil, fmt.Errorf("system collection %q cannot be granted to API keys", col)
		}
		seen := make(map[string]bool)
		var cleanActions []string
		for _, a := range actions {
			a = strings.ToLower(strings.TrimSpace(a))
			if !validAPIKeyActions[a] {
				return nil, fmt.Errorf("invalid action %q (allowed: list, view, create, update, delete, *)", a)
			}
			if !seen[a] {
				seen[a] = true
				cleanActions = append(cleanActions, a)
			}
		}
		if len(cleanActions) == 0 {
			return nil, fmt.Errorf("collection %q must have at least one action", col)
		}
		out[col] = cleanActions
	}
	return out, nil
}

// Create generates a new app-scoped API key, stores its SHA-256 hash, and returns the record along with the one-time raw secret.
func (s *APIKeyService) Create(ctx context.Context, req CreateAPIKeyRequest) (*APIKey, string, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, "", errors.New("name is required")
	}
	perms, err := normalizePermissions(req.Permissions)
	if err != nil {
		return nil, "", err
	}
	rawKey, err := generateRandomAPIKey()
	if err != nil {
		return nil, "", err
	}
	id, err := generateAPIKeyID()
	if err != nil {
		return nil, "", err
	}
	prefix := rawKey
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	permsJSON, err := json.Marshal(perms)
	if err != nil {
		return nil, "", err
	}

	var k APIKey
	var rawPerms []byte
	err = s.pool.QueryRow(ctx, `
		INSERT INTO _api_keys (id, name, key_prefix, key_hash, permissions, enabled, expires_at)
		VALUES ($1, $2, $3, $4, $5::jsonb, TRUE, $6)
		RETURNING id, name, key_prefix, permissions, enabled, expires_at, last_used_at, created_at, updated_at
	`, id, name, prefix, hashAPIKey(rawKey), string(permsJSON), req.ExpiresAt).Scan(
		&k.ID, &k.Name, &k.KeyPrefix, &rawPerms, &k.Enabled, &k.ExpiresAt, &k.LastUsedAt, &k.CreatedAt, &k.UpdatedAt,
	)
	if err != nil {
		return nil, "", err
	}
	_ = json.Unmarshal(rawPerms, &k.Permissions)
	return &k, rawKey, nil
}

func (s *APIKeyService) List(ctx context.Context) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, key_prefix, permissions, enabled, expires_at, last_used_at, created_at, updated_at
		FROM _api_keys
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []APIKey
	for rows.Next() {
		var k APIKey
		var rawPerms []byte
		if err := rows.Scan(&k.ID, &k.Name, &k.KeyPrefix, &rawPerms, &k.Enabled, &k.ExpiresAt, &k.LastUsedAt, &k.CreatedAt, &k.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(rawPerms, &k.Permissions)
		list = append(list, k)
	}
	if list == nil {
		list = []APIKey{}
	}
	return list, rows.Err()
}

func (s *APIKeyService) Update(ctx context.Context, id string, req UpdateAPIKeyRequest) (*APIKey, error) {
	var currentName string
	var currentPermsRaw []byte
	var currentEnabled bool
	var currentExpires *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT name, permissions, enabled, expires_at FROM _api_keys WHERE id = $1
	`, id).Scan(&currentName, &currentPermsRaw, &currentEnabled, &currentExpires)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.New("api key not found")
		}
		return nil, err
	}

	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" {
			return nil, errors.New("name cannot be empty")
		}
		currentName = n
	}
	if req.Permissions != nil {
		perms, err := normalizePermissions(req.Permissions)
		if err != nil {
			return nil, err
		}
		currentPermsRaw, err = json.Marshal(perms)
		if err != nil {
			return nil, err
		}
	}
	if req.Enabled != nil {
		currentEnabled = *req.Enabled
	}
	if req.ExpiresAt != nil {
		currentExpires = req.ExpiresAt
	}

	var k APIKey
	var rawPerms []byte
	err = s.pool.QueryRow(ctx, `
		UPDATE _api_keys
		SET name = $2, permissions = $3::jsonb, enabled = $4, expires_at = $5, updated_at = NOW()
		WHERE id = $1
		RETURNING id, name, key_prefix, permissions, enabled, expires_at, last_used_at, created_at, updated_at
	`, id, currentName, string(currentPermsRaw), currentEnabled, currentExpires).Scan(
		&k.ID, &k.Name, &k.KeyPrefix, &rawPerms, &k.Enabled, &k.ExpiresAt, &k.LastUsedAt, &k.CreatedAt, &k.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(rawPerms, &k.Permissions)
	return &k, nil
}

func (s *APIKeyService) Delete(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM _api_keys WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("api key not found")
	}
	return nil
}

// Authenticate validates an API key and returns scoped AuthClaims with Role = "service_account".
func (s *APIKeyService) Authenticate(ctx context.Context, rawKey string) (*AuthClaims, error) {
	if s == nil || s.pool == nil || !strings.HasPrefix(rawKey, APIKeyPrefix) {
		return nil, ErrInvalidToken
	}
	var id, name string
	var rawPerms []byte
	var enabled bool
	var expiresAt *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, permissions, enabled, expires_at
		FROM _api_keys
		WHERE key_hash = $1
	`, hashAPIKey(rawKey)).Scan(&id, &name, &rawPerms, &enabled, &expiresAt)
	if err != nil {
		return nil, ErrInvalidToken
	}
	if !enabled {
		return nil, ErrInvalidToken
	}
	if expiresAt != nil && time.Now().After(*expiresAt) {
		return nil, ErrInvalidToken
	}
	var perms map[string][]string
	if err := json.Unmarshal(rawPerms, &perms); err != nil {
		return nil, ErrInvalidToken
	}
	// Best-effort last_used_at update without blocking auth on write contention.
	_, _ = s.pool.Exec(ctx, `UPDATE _api_keys SET last_used_at = NOW() WHERE id = $1`, id)

	return &AuthClaims{
		Scope:             "api_key",
		UserID:            id,
		Email:             name,
		Role:              "service_account",
		APIKeyID:          id,
		APIKeyPermissions: perms,
	}, nil
}
