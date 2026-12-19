package services

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/techasit5415/microbase/internal/models"
	"strings"
	"time"
)

const tokenTTL = 24 * time.Hour

var (
	ErrEmailExists        = errors.New("email already registered")
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrInvalidToken       = errors.New("invalid or expired token")
	ErrMissingJWTSecret   = errors.New("JWT_SECRET is not configured")
)

type AuthClaims struct {
	Scope             string              `json:"scope,omitempty"`
	UserID            string              `json:"user_id"`
	Email             string              `json:"email"`
	Role              string              `json:"role"`
	RecordID          string              `json:"record_id,omitempty"`
	Collection        string              `json:"collection,omitempty"`
	TokenKey          string              `json:"tk,omitempty"`
	APIKeyID          string              `json:"api_key_id,omitempty"`
	APIKeyPermissions map[string][]string `json:"-"`
	jwt.RegisteredClaims
}

// AllowsCollectionAction checks if an API key service_account claim permits the given action on the collection.
func (c *AuthClaims) AllowsCollectionAction(collection, action string) bool {
	if c == nil || c.Role != "service_account" || c.APIKeyPermissions == nil {
		return false
	}
	if strings.HasPrefix(collection, "_") {
		return false
	}
	checkActions := func(actions []string) bool {
		for _, a := range actions {
			if a == "*" || a == action {
				return true
			}
		}
		return false
	}
	if actions, ok := c.APIKeyPermissions[collection]; ok && checkActions(actions) {
		return true
	}
	if actions, ok := c.APIKeyPermissions["*"]; ok && checkActions(actions) {
		return true
	}
	return false
}

type AuthService struct {
	pool      *pgxpool.Pool
	jwtSecret []byte
	apiKeySvc *APIKeyService
}

func NewAuthService(p *pgxpool.Pool, k string) *AuthService {
	return &AuthService{pool: p, jwtSecret: []byte(k)}
}

func (s *AuthService) SetAPIKeyService(k *APIKeyService) {
	s.apiKeySvc = k
}

// ResolveToken validates either an app-scoped API key (mbk_...) or a JWT session token.
func (s *AuthService) ResolveToken(ctx context.Context, tokenStr string) (*AuthClaims, error) {
	if strings.HasPrefix(tokenStr, APIKeyPrefix) {
		if s.apiKeySvc == nil {
			return nil, ErrInvalidToken
		}
		return s.apiKeySvc.Authenticate(ctx, tokenStr)
	}
	claims, err := s.ParseToken(tokenStr)
	if err != nil {
		return nil, err
	}
	if err := s.VerifySession(ctx, claims); err != nil {
		return nil, err
	}
	return claims, nil
}
func session(v string) string {
	s := sha256.Sum256([]byte(strings.TrimSpace(v)))
	return hex.EncodeToString(s[:8])
}
func (s *AuthService) GenerateToken(u models.User) (string, error) {
	if len(s.jwtSecret) == 0 || u.Role != "superuser" {
		return "", ErrInvalidToken
	}
	var v string
	if s.pool != nil {
		if err := s.pool.QueryRow(context.Background(), `SELECT password_hash || ':' || session_version::text FROM _superusers WHERE id::text=$1`, u.ID).Scan(&v); err != nil {
			return "", ErrInvalidToken
		}
	}
	n := time.Now()
	c := AuthClaims{UserID: u.ID, Email: u.Email, Role: "superuser", TokenKey: session(v), RegisteredClaims: jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(n), ExpiresAt: jwt.NewNumericDate(n.Add(tokenTTL))}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(s.jwtSecret)
}
func (s *AuthService) GenerateCollectionToken(col, id, email, role string) (string, error) {
	if len(s.jwtSecret) == 0 || !models.IsValidIdentifier(col) || id == "" {
		return "", ErrInvalidToken
	}
	if role == "" {
		role = "user"
	}
	var v string
	if s.pool != nil {
		_ = s.pool.QueryRow(context.Background(), fmt.Sprintf(`SELECT COALESCE(token_key,'') FROM "%s" WHERE id::text=$1`, col), id).Scan(&v)
	}
	n := time.Now()
	c := AuthClaims{RecordID: id, Collection: col, Email: email, Role: role, TokenKey: session(v), RegisteredClaims: jwt.RegisteredClaims{Subject: id, IssuedAt: jwt.NewNumericDate(n), ExpiresAt: jwt.NewNumericDate(n.Add(tokenTTL))}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(s.jwtSecret)
}
func (s *AuthService) VerifySession(x context.Context, c *AuthClaims) error {
	if s.pool == nil || c == nil {
		return nil
	}
	if c.Role == "service_account" {
		return nil
	}
	var v string
	var e error
	if c.Role == "superuser" {
		e = s.pool.QueryRow(x, `SELECT password_hash || ':' || session_version::text FROM _superusers WHERE id::text=$1`, c.UserID).Scan(&v)
	} else if models.IsValidIdentifier(c.Collection) && c.RecordID != "" {
		e = s.pool.QueryRow(x, fmt.Sprintf(`SELECT COALESCE(token_key,'') FROM "%s" WHERE id::text=$1`, c.Collection), c.RecordID).Scan(&v)
	} else {
		return ErrInvalidToken
	}
	if e != nil || subtle.ConstantTimeCompare([]byte(c.TokenKey), []byte(session(v))) != 1 {
		return ErrInvalidToken
	}
	return nil
}
func (s *AuthService) ParseToken(v string) (*AuthClaims, error) {
	if len(s.jwtSecret) == 0 {
		return nil, ErrMissingJWTSecret
	}
	t, e := jwt.ParseWithClaims(v, &AuthClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, ErrInvalidToken
		}
		return s.jwtSecret, nil
	})
	if e != nil || !t.Valid {
		return nil, ErrInvalidToken
	}
	c, ok := t.Claims.(*AuthClaims)
	if !ok || c.Scope != "" || c.ExpiresAt == nil {
		return nil, ErrInvalidToken
	}
	return c, nil
}
func (s *AuthService) GenerateFileToken(c *AuthClaims) (string, error) {
	if c == nil || len(s.jwtSecret) == 0 {
		return "", ErrInvalidToken
	}
	n := time.Now()
	expires := n.Add(2 * time.Minute)
	if c.ExpiresAt != nil && c.ExpiresAt.Time.Before(expires) {
		expires = c.ExpiresAt.Time
	}
	sub := c.RecordID
	if sub == "" {
		sub = c.UserID
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, AuthClaims{
		Scope:      "file",
		UserID:     c.UserID,
		RecordID:   c.RecordID,
		Collection: c.Collection,
		Email:      c.Email,
		Role:       c.Role,
		TokenKey:   c.TokenKey,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   sub,
			IssuedAt:  jwt.NewNumericDate(n),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
	}).SignedString(s.jwtSecret)
}
func (s *AuthService) ValidateFileToken(v string) (*AuthClaims, error) {
	return s.ValidateFileTokenWithContext(context.Background(), v)
}
func (s *AuthService) ValidateFileTokenWithContext(ctx context.Context, v string) (*AuthClaims, error) {
	if len(s.jwtSecret) == 0 {
		return nil, ErrMissingJWTSecret
	}
	t, e := jwt.ParseWithClaims(v, &AuthClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, ErrInvalidToken
		}
		return s.jwtSecret, nil
	})
	if e != nil || !t.Valid {
		return nil, ErrInvalidToken
	}
	c, ok := t.Claims.(*AuthClaims)
	if !ok || c.Scope != "file" || c.ExpiresAt == nil {
		return nil, ErrInvalidToken
	}
	if err := s.VerifySession(ctx, c); err != nil {
		return nil, ErrInvalidToken
	}
	return c, nil
}
