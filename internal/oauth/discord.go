package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/oauth2"
)

var discordEndpoint = oauth2.Endpoint{
	AuthURL:  "https://discord.com/api/oauth2/authorize",
	TokenURL: "https://discord.com/api/oauth2/token",
}

// DiscordProvider implements OAuth2 login against Discord API v10.
type DiscordProvider struct {
	cfg *oauth2.Config
}

// NewDiscordProvider constructs a DiscordProvider.
func NewDiscordProvider(clientID, clientSecret, redirectURL string) *DiscordProvider {
	return &DiscordProvider{
		cfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			Scopes:       []string{"identify", "email"},
			Endpoint:     discordEndpoint,
		},
	}
}

func (d *DiscordProvider) AuthURL(state string, opts ...oauth2.AuthCodeOption) string {
	return d.cfg.AuthCodeURL(state, opts...)
}

func (d *DiscordProvider) AuthURLWithPKCE(state, codeVerifier string) string {
	if codeVerifier == "" {
		return d.AuthURL(state)
	}
	return d.cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(codeVerifier))
}

func (d *DiscordProvider) ExchangeUserWithPKCE(ctx context.Context, code, codeVerifier string) (*ExternalUser, error) {
	return d.ExchangeUser(ctx, code, codeVerifier, "")
}

func (d *DiscordProvider) ExchangeUser(ctx context.Context, code, verifier, nonce string) (*ExternalUser, error) {
	var opts []oauth2.AuthCodeOption
	if verifier != "" {
		opts = append(opts, oauth2.VerifierOption(verifier))
	}
	token, err := d.cfg.Exchange(ctx, code, opts...)
	if err != nil {
		return nil, fmt.Errorf("discord token exchange: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://discord.com/api/users/@me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)

	resp, err := (&http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("discord userinfo request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discord userinfo returned HTTP %d", resp.StatusCode)
	}

	var profile struct {
		ID       string `json:"id"`
		Email    string `json:"email"`
		Verified bool   `json:"verified"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&profile); err != nil {
		return nil, fmt.Errorf("decode discord profile: %w", err)
	}
	if profile.ID == "" || profile.Email == "" {
		return nil, fmt.Errorf("discord profile missing id or email")
	}
	if !profile.Verified {
		return nil, fmt.Errorf("discord account email is not verified")
	}

	verified := true
	return &ExternalUser{
		Provider:       "discord",
		ProviderUserID: profile.ID,
		Email:          profile.Email,
		EmailVerified:  &verified,
		AccessToken:    token.AccessToken,
	}, nil
}
