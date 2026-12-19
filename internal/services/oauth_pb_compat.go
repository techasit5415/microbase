package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/oauth"
)

const oauthPKCENonceTTL = 10 * time.Minute

// PBAuthMethodProvider matches PocketBase v0.23+ listAuthMethods() oauth2 provider format.
type PBAuthMethodProvider struct {
	Name                string `json:"name"`
	DisplayName         string `json:"displayName"`
	State               string `json:"state"`
	CodeVerifier        string `json:"codeVerifier"`
	CodeChallenge       string `json:"codeChallenge"`
	CodeChallengeMethod string `json:"codeChallengeMethod"`
	AuthURL             string `json:"authURL"`
	AuthURLCompat       string `json:"authUrl"`
}

// PBAuthMethodsResponse matches PocketBase v0.23+ GET /api/collections/:name/auth-methods.
type PBAuthMethodsResponse struct {
	Password struct {
		Enabled        bool     `json:"enabled"`
		IdentityFields []string `json:"identityFields"`
	} `json:"password"`
	OAuth2 struct {
		Enabled   bool                   `json:"enabled"`
		Providers []PBAuthMethodProvider `json:"providers"`
	} `json:"oauth2"`
	OTP struct {
		Enabled  bool `json:"enabled"`
		Duration int  `json:"duration"`
	} `json:"otp"`
	MFA struct {
		Enabled  bool `json:"enabled"`
		Duration int  `json:"duration"`
	} `json:"mfa"`
}

// PBAuthWithOAuth2Request matches PocketBase POST /api/collections/:name/auth-with-oauth2.
type PBAuthWithOAuth2Request struct {
	Provider     string         `json:"provider"`
	Code         string         `json:"code"`
	CodeVerifier string         `json:"codeVerifier"`
	RedirectURL  string         `json:"redirectURL"`
	RedirectUrl  string         `json:"redirectUrl"`
	CreateData   map[string]any `json:"createData"`
}

// PBAuthWithOAuth2Meta matches PocketBase OAuth2 response meta payload.
type PBAuthWithOAuth2Meta struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Username    string         `json:"username"`
	Email       string         `json:"email"`
	AvatarURL   string         `json:"avatarURL"`
	AccessToken string         `json:"accessToken"`
	RawUser     map[string]any `json:"rawUser"`
}

// PBAuthWithOAuth2Response matches PocketBase POST /api/collections/:name/auth-with-oauth2 response.
type PBAuthWithOAuth2Response struct {
	Token  string               `json:"token"`
	Record models.Record        `json:"record"`
	Meta   PBAuthWithOAuth2Meta `json:"meta"`
}

func oauthPKCENonceKey(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return "oauth_pkce_nonce:" + hex.EncodeToString(sum[:])
}

// CollectionAuthMethods returns PocketBase v0.23+ compatible auth methods for an auth collection.
func (s *OAuthService) CollectionAuthMethods(ctx context.Context, col *models.Collection) (*PBAuthMethodsResponse, error) {
	if col == nil || col.Type != "auth" {
		return nil, fmt.Errorf("%w: collection is not an auth collection", ErrInvalidInput)
	}
	providers, err := s.ListProviders(ctx)
	if err != nil {
		return nil, err
	}

	res := &PBAuthMethodsResponse{}
	res.Password.Enabled = true
	res.Password.IdentityFields = []string{"email"}
	res.OTP.Duration = 300
	res.MFA.Duration = 300
	res.OAuth2.Providers = make([]PBAuthMethodProvider, 0)

	for _, p := range providers {
		if !p.Enabled || p.ClientID == "" || !p.HasSecret {
			continue
		}
		cfg, cfgErr := s.getProviderConfig(ctx, p.Name)
		if cfgErr != nil {
			continue
		}
		prov, provErr := oauth.BuildProvider(ctx, *cfg, "")
		if provErr != nil {
			continue
		}

		state := generateRandomHex(16)
		verifier := oauth2.GenerateVerifier()
		challenge := oauth2.S256ChallengeFromVerifier(verifier)
		nonce := generateRandomHex(32)
		if s.cache != nil {
			_ = s.cache.Set(ctx, oauthPKCENonceKey(verifier), nonce, oauthPKCENonceTTL)
		}

		rawAuthURL := prov.AuthURL(
			state,
			oauth2.S256ChallengeOption(verifier),
			oauth2.SetAuthURLParam("nonce", nonce),
		)
		// PocketBase JS SDK concatenates `provider.authURL + encodeURIComponent(redirectURL)`.
		if !strings.HasSuffix(rawAuthURL, "redirect_uri=") {
			sep := "&"
			if !strings.Contains(rawAuthURL, "?") {
				sep = "?"
			}
			rawAuthURL += sep + "redirect_uri="
		}

		res.OAuth2.Providers = append(res.OAuth2.Providers, PBAuthMethodProvider{
			Name:                p.Name,
			DisplayName:         p.DisplayName,
			State:               state,
			CodeVerifier:        verifier,
			CodeChallenge:       challenge,
			CodeChallengeMethod: "S256",
			AuthURL:             rawAuthURL,
			AuthURLCompat:       rawAuthURL,
		})
	}
	res.OAuth2.Enabled = len(res.OAuth2.Providers) > 0
	return res, nil
}

// AuthWithOAuth2Code handles PocketBase SDK authWithOAuth2Code() exchange and user upsert.
func (s *OAuthService) AuthWithOAuth2Code(ctx context.Context, col *models.Collection, req PBAuthWithOAuth2Request) (*PBAuthWithOAuth2Response, error) {
	if col == nil || col.Type != "auth" {
		return nil, fmt.Errorf("%w: collection is not an auth collection", ErrInvalidInput)
	}
	providerName := strings.TrimSpace(req.Provider)
	code := strings.TrimSpace(req.Code)
	verifier := strings.TrimSpace(req.CodeVerifier)
	redirectURL := strings.TrimSpace(req.RedirectURL)
	if redirectURL == "" {
		redirectURL = strings.TrimSpace(req.RedirectUrl)
	}
	if providerName == "" || code == "" || redirectURL == "" {
		return nil, fmt.Errorf("%w: provider, code, and redirectURL are required", ErrInvalidInput)
	}
	if !isAllowedRedirectURL(redirectURL) {
		return nil, fmt.Errorf("%w: redirectURL origin is not in allowed origins", ErrInvalidInput)
	}

	cfg, err := s.getProviderConfig(ctx, providerName)
	if err != nil {
		return nil, err
	}
	prov, err := oauth.BuildProvider(ctx, *cfg, redirectURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	var nonce string
	if verifier != "" && s.cache != nil {
		if cached, cacheErr := s.cache.Get(ctx, oauthPKCENonceKey(verifier)); cacheErr == nil {
			nonce = cached
			_ = s.cache.Delete(ctx, oauthPKCENonceKey(verifier))
		}
	}

	extUser, err := prov.ExchangeUser(ctx, code, verifier, nonce)
	if err != nil {
		return nil, err
	}
	if err := oauth.CheckAllowedClaims(cfg.AllowedClaims, extUser.RawClaims); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}

	user, err := s.findOrCreateUser(ctx, col.Name, extUser)
	if err != nil {
		return nil, err
	}

	token, err := s.auth.GenerateCollectionToken(col.Name, user.ID, user.Email, user.Role)
	if err != nil {
		return nil, err
	}

	// Fetch the full record from the auth collection to return PocketBase-compatible record fields.
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT * FROM "%s" WHERE id::text = $1`, col.Name), user.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rec := models.Record{
		"id":         user.ID,
		"email":      user.Email,
		"created_at": user.CreatedAt,
		"updated_at": user.UpdatedAt,
	}
	if rows.Next() {
		descs := rows.FieldDescriptions()
		vals, _ := rows.Values()
		rec = make(models.Record, len(descs))
		for i, fd := range descs {
			name := string(fd.Name)
			if name == "password_hash" || name == "token_key" {
				continue
			}
			rec[name] = vals[i]
		}
	}

	claims := &AuthClaims{Collection: col.Name, RecordID: user.ID, Email: user.Email, Role: user.Role}
	visible := VisibleRecord(col, claims, rec)

	metaName, _ := extUser.RawClaims["name"].(string)
	metaUsername, _ := extUser.RawClaims["preferred_username"].(string)
	metaAvatar, _ := extUser.RawClaims["picture"].(string)

	return &PBAuthWithOAuth2Response{
		Token:  token,
		Record: visible,
		Meta: PBAuthWithOAuth2Meta{
			ID:          extUser.ProviderUserID,
			Name:        metaName,
			Username:    metaUsername,
			Email:       extUser.Email,
			AvatarURL:   metaAvatar,
			AccessToken: extUser.AccessToken,
			RawUser:     extUser.RawClaims,
		},
	}, nil
}
