package oauth

import (
	"context"
	"fmt"
	"golang.org/x/oauth2"
)

// ProviderConfig holds persisted settings for an OAuth2/OIDC or Custom IAM provider.
type ProviderConfig struct {
	Name          string              `json:"name"`
	DisplayName   string              `json:"display_name"`
	Enabled       bool                `json:"enabled"`
	ClientID      string              `json:"client_id"`
	ClientSecret  string              `json:"client_secret,omitempty"`
	HasSecret     bool                `json:"has_secret"`
	IssuerURL     string              `json:"issuer_url,omitempty"`
	AuthURL       string              `json:"auth_url,omitempty"`
	TokenURL      string              `json:"token_url,omitempty"`
	UserInfoURL   string              `json:"userinfo_url,omitempty"`
	ProfileAPIURL string              `json:"profile_api_url,omitempty"`
	ProfileAPIKey string              `json:"profile_api_key,omitempty"`
	HasAPIKey     bool                `json:"has_api_key"`
	Scopes        string              `json:"scopes,omitempty"`
	FieldMapping  map[string]string   `json:"field_mapping,omitempty"`
	AllowedClaims map[string][]string `json:"allowed_claims,omitempty"`
}

// ExternalUser represents normalized identity data + mapped custom claims returned by an external IdP.
type ExternalUser struct {
	Provider       string
	ProviderUserID string
	Email          string
	EmailVerified  *bool
	AccessToken    string
	ExtraFields    map[string]any
	RawClaims      map[string]any
}

// Provider defines the contract implemented by Google, Discord, and Generic OIDC / Custom IAM.
type Provider interface {
	AuthURL(state string, opts ...oauth2.AuthCodeOption) string
	ExchangeUser(ctx context.Context, code string, verifier, nonce string) (*ExternalUser, error)
}

// PKCEProvider optionally extends Provider with RFC 7636 S256 PKCE code challenge / verifier support.
type PKCEProvider interface {
	Provider
	AuthURLWithPKCE(state, codeVerifier string) string
	ExchangeUserWithPKCE(ctx context.Context, code, codeVerifier string) (*ExternalUser, error)
}

// BuildProvider instantiates a concrete OAuth2/OIDC provider from stored config.
func BuildProvider(ctx context.Context, cfg ProviderConfig, redirectURL string) (Provider, error) {
	if !cfg.Enabled {
		return nil, fmt.Errorf("provider %q is disabled", cfg.Name)
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, fmt.Errorf("provider %q is missing client_id or client_secret", cfg.Name)
	}

	switch cfg.Name {
	case "google":
		return NewGoogleProvider(cfg.ClientID, cfg.ClientSecret, redirectURL), nil
	case "discord":
		return NewDiscordProvider(cfg.ClientID, cfg.ClientSecret, redirectURL), nil
	case "oidc":
		return NewOIDCProvider(ctx, cfg, redirectURL)
	default:
		if cfg.IssuerURL != "" || (cfg.AuthURL != "" && cfg.TokenURL != "") {
			return NewOIDCProvider(ctx, cfg, redirectURL)
		}
		return nil, fmt.Errorf("unsupported oauth provider %q", cfg.Name)
	}
}
