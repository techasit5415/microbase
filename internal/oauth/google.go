package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// GoogleProvider implements OAuth2 login against Google Identity Services.
type GoogleProvider struct {
	cfg *oauth2.Config
}

// NewGoogleProvider constructs a GoogleProvider.
func NewGoogleProvider(clientID, clientSecret, redirectURL string) *GoogleProvider {
	return &GoogleProvider{
		cfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			Scopes:       []string{"openid", "email", "profile"},
			Endpoint:     google.Endpoint,
		},
	}
}

func (g *GoogleProvider) AuthURL(state string, opts ...oauth2.AuthCodeOption) string {
	return g.cfg.AuthCodeURL(state, append(opts, oauth2.AccessTypeOffline)...)
}

func (g *GoogleProvider) AuthURLWithPKCE(state, codeVerifier string) string {
	if codeVerifier == "" {
		return g.AuthURL(state)
	}
	return g.cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(codeVerifier))
}

func (g *GoogleProvider) ExchangeUserWithPKCE(ctx context.Context, code, codeVerifier string) (*ExternalUser, error) {
	return g.ExchangeUser(ctx, code, codeVerifier, "")
}

func (g *GoogleProvider) ExchangeUser(ctx context.Context, code, verifier, nonce string) (*ExternalUser, error) {
	var opts []oauth2.AuthCodeOption
	if verifier != "" {
		opts = append(opts, oauth2.VerifierOption(verifier))
	}
	token, err := g.cfg.Exchange(ctx, code, opts...)
	if err != nil {
		return nil, fmt.Errorf("google token exchange: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/userinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)

	resp, err := (&http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("google userinfo request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("google userinfo returned HTTP %d", resp.StatusCode)
	}

	var profile struct {
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&profile); err != nil {
		return nil, fmt.Errorf("decode google profile: %w", err)
	}
	if profile.Sub == "" || profile.Email == "" {
		return nil, fmt.Errorf("google profile missing sub or email")
	}
	if !profile.EmailVerified {
		return nil, fmt.Errorf("google account email is not verified")
	}

	verified := true
	return &ExternalUser{
		Provider:       "google",
		ProviderUserID: profile.Sub,
		Email:          profile.Email,
		EmailVerified:  &verified,
		AccessToken:    token.AccessToken,
	}, nil
}
