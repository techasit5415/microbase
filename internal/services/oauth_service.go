package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/oauth2"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/techasit5415/microbase/internal/cache"
	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/oauth"
)

const (
	oauthStateTTL = 5 * time.Minute
	oauthCodeTTL  = 60 * time.Second
)

var (
	ErrProviderNotFound            = errors.New("oauth provider not found")
	ErrInvalidState                = errors.New("invalid or expired oauth state")
	ErrInvalidCode                 = errors.New("invalid or expired exchange code")
	ErrAuthCollectionNotConfigured = errors.New("oauth auth_collection is not configured")
)

// UpdateProviderRequest is the payload accepted by PUT /api/oauth/providers/:name.
type UpdateProviderRequest struct {
	DisplayName   string              `json:"display_name"`
	Enabled       bool                `json:"enabled"`
	ClientID      string              `json:"client_id"`
	ClientSecret  string              `json:"client_secret"`
	IssuerURL     string              `json:"issuer_url"`
	AuthURL       string              `json:"auth_url"`
	TokenURL      string              `json:"token_url"`
	UserInfoURL   string              `json:"userinfo_url"`
	ProfileAPIURL string              `json:"profile_api_url"`
	ProfileAPIKey string              `json:"profile_api_key"`
	Scopes        string              `json:"scopes"`
	FieldMapping  map[string]string   `json:"field_mapping"`
	AllowedClaims map[string][]string `json:"allowed_claims"`
}

// AuthMethodProvider describes an enabled OAuth2/OIDC provider for client discovery.
type AuthMethodProvider struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	AuthURL     string `json:"auth_url"`
}

// AuthMethodsResponse mirrors PocketBase's auth methods discovery payload.
type AuthMethodsResponse struct {
	Password bool `json:"password"`
	OAuth2   struct {
		Enabled   bool                 `json:"enabled"`
		Providers []AuthMethodProvider `json:"providers"`
	} `json:"oauth2"`
}

type oauthStatePayload struct {
	Verifier       string `json:"verifier"`
	Nonce          string `json:"nonce"`
	Provider       string `json:"provider"`
	RedirectTo     string `json:"redirect_to,omitempty"`
	AuthCollection string `json:"auth_collection"`
	CodeVerifier   string `json:"code_verifier,omitempty"`
}

// OAuthCallbackResult contains either a direct AuthResponse or a redirect URL with one-time code.
type OAuthCallbackResult struct {
	Auth        *models.AuthResponse
	RedirectURL string
}

// OAuthService manages OAuth2/OIDC provider settings and external account sign-in.
type OAuthService struct {
	pool  *pgxpool.Pool
	cache cache.CacheStore
	auth  *AuthService
	cfg   *config.Config
}

// NewOAuthService constructs an OAuthService.
func NewOAuthService(pool *pgxpool.Pool, c cache.CacheStore, authSvc *AuthService) *OAuthService {
	return &OAuthService{pool: pool, cache: c, auth: authSvc}
}

func (s *OAuthService) SetConfig(cfg *config.Config) {
	s.cfg = cfg
}

func (s *OAuthService) applyOAuthOverride(p *oauth.ProviderConfig, includeSecrets bool) {
	if s.cfg == nil || p == nil {
		return
	}
	ov, ok := s.cfg.OAuthOverrides[p.Name]
	if !ok || !ov.Managed {
		return
	}
	if ov.Enabled != nil {
		p.Enabled = *ov.Enabled
	}
	if ov.ClientID != "" {
		p.ClientID = ov.ClientID
	}
	if ov.ClientSecret != "" {
		p.HasSecret = true
		if includeSecrets {
			p.ClientSecret = ov.ClientSecret
		}
	}
	if ov.IssuerURL != "" {
		p.IssuerURL = ov.IssuerURL
	}
	if ov.AuthURL != "" {
		p.AuthURL = ov.AuthURL
	}
	if ov.TokenURL != "" {
		p.TokenURL = ov.TokenURL
	}
	if ov.UserInfoURL != "" {
		p.UserInfoURL = ov.UserInfoURL
	}
	if ov.ProfileAPIURL != "" {
		p.ProfileAPIURL = ov.ProfileAPIURL
	}
	if ov.ProfileAPIKey != "" {
		p.HasAPIKey = true
		if includeSecrets {
			p.ProfileAPIKey = ov.ProfileAPIKey
		}
	}
}

// ListProviders returns all OAuth2/OIDC provider configurations with secrets masked.
func (s *OAuthService) ListProviders(ctx context.Context) ([]oauth.ProviderConfig, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, display_name, enabled, client_id, client_secret, issuer_url,
		       auth_url, token_url, userinfo_url, profile_api_url, profile_api_key, scopes, field_mapping, allowed_claims
		FROM _oauth_providers
		ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list oauth providers: %w", err)
	}
	defer rows.Close()

	list := make([]oauth.ProviderConfig, 0)
	for rows.Next() {
		var p oauth.ProviderConfig
		var secret, apiKey string
		var rawMap, rawAllowed []byte
		if err := rows.Scan(&p.Name, &p.DisplayName, &p.Enabled, &p.ClientID, &secret, &p.IssuerURL, &p.AuthURL, &p.TokenURL, &p.UserInfoURL, &p.ProfileAPIURL, &apiKey, &p.Scopes, &rawMap, &rawAllowed); err != nil {
			return nil, err
		}
		p.HasSecret = secret != ""
		p.HasAPIKey = apiKey != ""
		_ = json.Unmarshal(rawMap, &p.FieldMapping)
		_ = json.Unmarshal(rawAllowed, &p.AllowedClaims)
		s.applyOAuthOverride(&p, false)
		list = append(list, p)
	}
	return list, rows.Err()
}

// UpdateProvider persists provider configuration without exposing or wiping existing secrets.
func (s *OAuthService) UpdateProvider(ctx context.Context, name string, req UpdateProviderRequest) (*oauth.ProviderConfig, error) {
	if s.cfg != nil {
		if override, ok := s.cfg.OAuthOverrides[name]; ok && override.Managed {
			return nil, fmt.Errorf("%w: provider is managed by configuration", ErrForbidden)
		}
	}
	var p oauth.ProviderConfig
	var secret, apiKey string
	var rawMap, rawAllowed []byte
	if req.FieldMapping == nil {
		req.FieldMapping = map[string]string{}
	}
	if req.AllowedClaims == nil {
		req.AllowedClaims = map[string][]string{}
	}
	mapJSON, _ := json.Marshal(req.FieldMapping)
	allowedJSON, _ := json.Marshal(req.AllowedClaims)

	newAuthURL := strings.TrimSpace(req.AuthURL)
	newTokenURL := strings.TrimSpace(req.TokenURL)
	newProfileAPIURL := strings.TrimSpace(req.ProfileAPIURL)
	var oldAuthURL, oldTokenURL, oldProfileAPIURL string
	_ = s.pool.QueryRow(ctx, `SELECT auth_url, token_url, profile_api_url FROM _oauth_providers WHERE name = $1`, name).Scan(&oldAuthURL, &oldTokenURL, &oldProfileAPIURL)
	clearSecret := strings.TrimSpace(req.ClientSecret) == "" && (oldAuthURL != newAuthURL || oldTokenURL != newTokenURL)
	clearAPIKey := strings.TrimSpace(req.ProfileAPIKey) == "" && oldProfileAPIURL != newProfileAPIURL

	encClientSecret, err := EncryptSecret(strings.TrimSpace(req.ClientSecret))
	if err != nil {
		return nil, fmt.Errorf("encrypt oauth client_secret: %w", err)
	}
	encAPIKey, err := EncryptSecret(strings.TrimSpace(req.ProfileAPIKey))
	if err != nil {
		return nil, fmt.Errorf("encrypt oauth profile_api_key: %w", err)
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE _oauth_providers
		SET display_name = CASE WHEN $12 <> '' THEN $12 ELSE display_name END,
			enabled = $2,
			client_id = $3,
			client_secret = CASE WHEN $4 <> '' THEN $4 WHEN $15 OR issuer_url <> $5 OR auth_url <> $6 OR token_url <> $7 OR client_id <> $3 THEN '' ELSE client_secret END,
			issuer_url = $5,
			auth_url = $6,
			token_url = $7,
			userinfo_url = $8,
			profile_api_url = $13,
			profile_api_key = CASE WHEN $14 <> '' THEN $14 WHEN $16 OR profile_api_url <> $13 OR userinfo_url <> $8 THEN '' ELSE profile_api_key END,
			scopes = CASE WHEN $9 <> '' THEN $9 ELSE scopes END,
			field_mapping = $10,
			allowed_claims = $11,
			updated_at = NOW()
		WHERE name = $1
		RETURNING name, display_name, enabled, client_id, client_secret, issuer_url, auth_url, token_url, userinfo_url, profile_api_url, profile_api_key, scopes, field_mapping, allowed_claims`,
		name, req.Enabled, strings.TrimSpace(req.ClientID), encClientSecret,
		strings.TrimSpace(req.IssuerURL), newAuthURL, newTokenURL,
		strings.TrimSpace(req.UserInfoURL), strings.TrimSpace(req.Scopes), mapJSON, allowedJSON,
		strings.TrimSpace(req.DisplayName), newProfileAPIURL, encAPIKey, clearSecret, clearAPIKey,
	).Scan(&p.Name, &p.DisplayName, &p.Enabled, &p.ClientID, &secret, &p.IssuerURL, &p.AuthURL, &p.TokenURL, &p.UserInfoURL, &p.ProfileAPIURL, &apiKey, &p.Scopes, &rawMap, &rawAllowed)
	_ = json.Unmarshal(rawMap, &p.FieldMapping)
	_ = json.Unmarshal(rawAllowed, &p.AllowedClaims)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProviderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("update oauth provider: %w", err)
	}
	p.HasSecret = secret != ""
	p.HasAPIKey = apiKey != ""
	return &p, nil
}

// AuthMethods returns enabled authentication methods (password + enabled OAuth2/OIDC providers).
func (s *OAuthService) AuthMethods(ctx context.Context) (*AuthMethodsResponse, error) {
	providers, err := s.ListProviders(ctx)
	if err != nil {
		return nil, err
	}

	res := &AuthMethodsResponse{Password: true}
	res.OAuth2.Providers = make([]AuthMethodProvider, 0)
	for _, p := range providers {
		if p.Enabled && p.ClientID != "" && p.HasSecret {
			res.OAuth2.Providers = append(res.OAuth2.Providers, AuthMethodProvider{
				Name:        p.Name,
				DisplayName: p.DisplayName,
				AuthURL:     "/api/auth/oauth/" + p.Name,
			})
		}
	}
	res.OAuth2.Enabled = len(res.OAuth2.Providers) > 0
	return res, nil
}

// isAllowedRedirectURL validates redirect_to against configured AppURL and CORS_ORIGINS to prevent open redirects.
func isAllowedRedirectURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	targetOrigin := strings.ToLower(parsed.Scheme + "://" + parsed.Host)

	allowed := make([]string, 0, 4)
	if appURL := strings.TrimSpace(GetCachedAppSettings().AppURL); appURL != "" {
		if u, err := url.Parse(appURL); err == nil && u.Scheme != "" && u.Host != "" {
			allowed = append(allowed, strings.ToLower(u.Scheme+"://"+u.Host))
		}
	}
	if origins := strings.TrimSpace(os.Getenv("CORS_ORIGINS")); origins != "" {
		for _, o := range strings.Split(origins, ",") {
			o = strings.TrimSpace(o)
			if o == "" || o == "*" {
				continue
			}
			if u, err := url.Parse(o); err == nil && u.Scheme != "" && u.Host != "" {
				allowed = append(allowed, strings.ToLower(u.Scheme+"://"+u.Host))
			}
		}
	}
	for _, a := range allowed {
		if targetOrigin == a {
			return true
		}
	}
	return false
}

// StartAuth stores CSRF state (and optional external app redirect_to) in CacheStore.
func (s *OAuthService) StartAuth(ctx context.Context, providerName, callbackURL, redirectTo string) (string, error) {
	authCollection, err := s.authCollection(ctx)
	if err != nil {
		return "", err
	}
	if redirectTo != "" {
		if !isAllowedRedirectURL(redirectTo) {
			return "", fmt.Errorf("%w: redirect_to origin is not in allowed origins", ErrInvalidInput)
		}
	}

	cfg, err := s.getProviderConfig(ctx, providerName)
	if err != nil {
		return "", err
	}

	prov, err := oauth.BuildProvider(ctx, *cfg, callbackURL)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	state := generateRandomHex(16)
	verifier := oauth2.GenerateVerifier()
	nonce := generateRandomHex(32)
	payload, _ := json.Marshal(oauthStatePayload{
		Verifier:       verifier,
		Nonce:          nonce,
		Provider:       providerName,
		RedirectTo:     redirectTo,
		AuthCollection: authCollection,
		CodeVerifier:   verifier,
	})
	if err := s.cache.Set(ctx, oauthStateKey(state), string(payload), oauthStateTTL); err != nil {
		return "", fmt.Errorf("store oauth state: %w", err)
	}
	return prov.AuthURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce)), nil
}

// HandleCallback verifies CSRF state, signs in the user, and either returns JWT or issues a one-time code.
func (s *OAuthService) HandleCallback(ctx context.Context, providerName, code, state, callbackURL string) (*OAuthCallbackResult, error) {
	if code == "" || state == "" {
		return nil, ErrInvalidState
	}

	rawState, err := s.cache.Get(ctx, oauthStateKey(state))
	if err != nil {
		return nil, ErrInvalidState
	}
	_ = s.cache.Delete(ctx, oauthStateKey(state))

	var stateData oauthStatePayload
	if err := json.Unmarshal([]byte(rawState), &stateData); err != nil || stateData.Provider != providerName {
		return nil, ErrInvalidState
	}

	cfg, err := s.getProviderConfig(ctx, providerName)
	if err != nil {
		return nil, err
	}

	prov, err := oauth.BuildProvider(ctx, *cfg, callbackURL)
	if err != nil {
		return nil, err
	}

	verifier := stateData.Verifier
	if verifier == "" {
		verifier = stateData.CodeVerifier
	}
	if verifier == "" || stateData.Nonce == "" {
		return nil, ErrInvalidState
	}
	extUser, err := prov.ExchangeUser(ctx, code, verifier, stateData.Nonce)
	if err != nil {
		return nil, err
	}

	if err := oauth.CheckAllowedClaims(cfg.AllowedClaims, extUser.RawClaims); err != nil {
		if stateData.RedirectTo != "" {
			u, _ := url.Parse(stateData.RedirectTo)
			q := u.Query()
			q.Set("error", "access_denied")
			q.Set("reason", "claim_not_allowed")
			u.RawQuery = q.Encode()
			return &OAuthCallbackResult{RedirectURL: u.String()}, nil
		}
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}

	user, err := s.findOrCreateUser(ctx, stateData.AuthCollection, extUser)
	if err != nil {
		return nil, err
	}

	token, err := s.auth.GenerateCollectionToken(stateData.AuthCollection, user.ID, user.Email, user.Role)
	if err != nil {
		return nil, err
	}

	authRes := &models.AuthResponse{Token: token, User: *user}

	// If an external app supplied redirect_to, issue a short-lived one-time code instead of exposing JWT in URL.
	if stateData.RedirectTo != "" {
		oneTimeCode := generateRandomHex(24)
		encoded, _ := json.Marshal(authRes)
		if err := s.cache.Set(ctx, oauthCodeKey(oneTimeCode), string(encoded), oauthCodeTTL); err != nil {
			return nil, fmt.Errorf("store exchange code: %w", err)
		}

		u, _ := url.Parse(stateData.RedirectTo)
		q := u.Query()
		q.Set("code", oneTimeCode)
		u.RawQuery = q.Encode()
		return &OAuthCallbackResult{RedirectURL: u.String()}, nil
	}

	return &OAuthCallbackResult{Auth: authRes}, nil
}

// ExchangeCode swaps a one-time code from redirect_to for the signed JWT and user profile.
func (s *OAuthService) ExchangeCode(ctx context.Context, code string) (*models.AuthResponse, error) {
	if strings.TrimSpace(code) == "" {
		return nil, ErrInvalidCode
	}

	raw, err := s.cache.Get(ctx, oauthCodeKey(code))
	if err != nil {
		return nil, ErrInvalidCode
	}
	_ = s.cache.Delete(ctx, oauthCodeKey(code))

	var authRes models.AuthResponse
	if err := json.Unmarshal([]byte(raw), &authRes); err != nil {
		return nil, ErrInvalidCode
	}
	return &authRes, nil
}

func (s *OAuthService) getProviderConfig(ctx context.Context, name string) (*oauth.ProviderConfig, error) {
	var p oauth.ProviderConfig
	var rawMap, rawAllowed []byte
	err := s.pool.QueryRow(ctx, `
		SELECT name, display_name, enabled, client_id, client_secret, issuer_url,
		       auth_url, token_url, userinfo_url, profile_api_url, profile_api_key, scopes, field_mapping, allowed_claims
		FROM _oauth_providers
		WHERE name = $1`, name,
	).Scan(&p.Name, &p.DisplayName, &p.Enabled, &p.ClientID, &p.ClientSecret, &p.IssuerURL, &p.AuthURL, &p.TokenURL, &p.UserInfoURL, &p.ProfileAPIURL, &p.ProfileAPIKey, &p.Scopes, &rawMap, &rawAllowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProviderNotFound
	}
	if err != nil {
		return nil, err
	}
	if p.ClientSecret != "" {
		dec, decErr := DecryptSecret(p.ClientSecret)
		if decErr != nil {
			return nil, fmt.Errorf("decrypt oauth client_secret: %w", decErr)
		}
		p.ClientSecret = dec
	}
	if p.ProfileAPIKey != "" {
		dec, decErr := DecryptSecret(p.ProfileAPIKey)
		if decErr != nil {
			return nil, fmt.Errorf("decrypt oauth profile_api_key: %w", decErr)
		}
		p.ProfileAPIKey = dec
	}
	p.HasSecret = p.ClientSecret != ""
	p.HasAPIKey = p.ProfileAPIKey != ""
	_ = json.Unmarshal(rawMap, &p.FieldMapping)
	_ = json.Unmarshal(rawAllowed, &p.AllowedClaims)
	s.applyOAuthOverride(&p, true)
	return &p, nil
}

func (s *OAuthService) authCollection(ctx context.Context) (string, error) {
	name := strings.TrimSpace(GetCachedAppSettings().AuthCollection)
	if !models.IsValidIdentifier(name) {
		return "", ErrAuthCollectionNotConfigured
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM _collections WHERE name = $1 AND type = 'auth')`, name).Scan(&exists); err != nil || !exists {
		return "", ErrAuthCollectionNotConfigured
	}
	return name, nil
}

func (s *OAuthService) findOrCreateUser(ctx context.Context, authCollection string, ext *oauth.ExternalUser) (*models.User, error) {
	if !models.IsValidIdentifier(authCollection) {
		return nil, ErrAuthCollectionNotConfigured
	}
	email := strings.ToLower(strings.TrimSpace(ext.Email))

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var user models.User
	err = tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT u.id::text, u.email, COALESCE(u.password_hash, ''), 'user', u.created_at, u.updated_at
		FROM _oauth_accounts oa
		JOIN "%s" u ON u.id::text = oa.user_id::text
		WHERE oa.provider = $1 AND oa.provider_user_id = $2 AND oa.auth_collection = $3`, authCollection),
		ext.Provider, ext.ProviderUserID, authCollection,
	).Scan(&user.ID, &user.Email, &user.PasswordHash, &user.Role, &user.CreatedAt, &user.UpdatedAt)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		s.syncExtraFields(ctx, authCollection, user.ID, ext.ExtraFields)
		return &user, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// Try matching an existing user by email first (supports migrated TEXT-ID users without touching id).
	// SECURITY (MB-04): Refuse automatic account linking if the external IdP explicitly reports email_verified == false,
	// or if the email is a synthetic fallback (<sub@oidc.local>), preventing Pre-Account Takeover.
	if ext.EmailVerified != nil && !*ext.EmailVerified {
		return nil, fmt.Errorf("%w: external oauth account email is not verified", ErrForbidden)
	}
	err = pgx.ErrNoRows
	if !strings.HasSuffix(email, "@oidc.local") {
		err = tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT id::text, email, COALESCE(password_hash, ''), 'user', created_at, updated_at
			FROM "%s"
			WHERE LOWER(email) = LOWER($1)
			LIMIT 1`, authCollection),
			email,
		).Scan(&user.ID, &user.Email, &user.PasswordHash, &user.Role, &user.CreatedAt, &user.UpdatedAt)
		// If an existing account matches by email and the OIDC provider did NOT confirm email_verified=true,
		// refuse silent takeover of any pre-existing account (password-backed or OAuth-only) unless already linked in _oauth_accounts.
		if err == nil && (ext.EmailVerified == nil || !*ext.EmailVerified) {
			return nil, fmt.Errorf("%w: cannot auto-link existing account without verified email claim from provider", ErrForbidden)
		}
	}

	// Existing accounts must be linked explicitly; an email claim alone is not proof of ownership.
	if err == nil {
		return nil, fmt.Errorf("%w: account linking requires existing authentication", ErrForbidden)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		newID := GenerateFromPattern("[a-z0-9]{15}")
		newTokenKey := GenerateFromPattern("[a-zA-Z0-9]{50}")
		var hasTokenKeyCol bool
		_ = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = 'token_key')`, authCollection).Scan(&hasTokenKeyCol)
		if hasTokenKeyCol {
			err = tx.QueryRow(ctx, fmt.Sprintf(`
				INSERT INTO "%s" (id, email, token_key)
				VALUES ($1, $2, $3)
				RETURNING id::text, email, COALESCE(password_hash, ''), 'user', created_at, updated_at`, authCollection),
				newID, email, newTokenKey,
			).Scan(&user.ID, &user.Email, &user.PasswordHash, &user.Role, &user.CreatedAt, &user.UpdatedAt)
		} else {
			err = tx.QueryRow(ctx, fmt.Sprintf(`
				INSERT INTO "%s" (id, email)
				VALUES ($1, $2)
				RETURNING id::text, email, COALESCE(password_hash, ''), 'user', created_at, updated_at`, authCollection),
				newID, email,
			).Scan(&user.ID, &user.Email, &user.PasswordHash, &user.Role, &user.CreatedAt, &user.UpdatedAt)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("upsert oauth user: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO _oauth_accounts (user_id, provider, provider_user_id, auth_collection)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (provider, provider_user_id) DO NOTHING`,
		user.ID, ext.Provider, ext.ProviderUserID, authCollection,
	)
	if err != nil {
		return nil, fmt.Errorf("link oauth account: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return nil, fmt.Errorf("%w: provider account already linked", ErrForbidden)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.syncExtraFields(ctx, authCollection, user.ID, ext.ExtraFields)
	return &user, nil
}

func oauthStateKey(state string) string { return "oauth_state:" + state }
func oauthCodeKey(code string) string   { return "oauth_code:" + code }

func generateRandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func oauth2Verifier() string {
	// 32 random bytes -> 64 hex chars (valid RFC 7636 PKCE code_verifier length 43..128).
	return generateRandomHex(32)
}

func (s *OAuthService) syncExtraFields(ctx context.Context, authCollection, userID string, extra map[string]any) {
	if len(extra) == 0 {
		return
	}
	for col, val := range extra {
		if !models.IsValidIdentifier(col) || col == "id" || col == "email" || col == "password" || col == "password_hash" || col == "token_key" || col == "verified" {
			continue
		}
		_, _ = s.pool.Exec(ctx, fmt.Sprintf(`UPDATE "%s" SET "%s" = $2, updated_at = NOW() WHERE id::text = $1`, authCollection, col), userID, val)
	}
}
