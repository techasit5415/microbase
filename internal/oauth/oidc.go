package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var urlTemplateRe = regexp.MustCompile(`\{([a-zA-Z0-9_.-]+)\}`)

// OIDCProvider supports both standard OIDC discovery and custom OAuth2/IAM endpoints with JSON claim mapping.
type OIDCProvider struct {
	providerName  string
	cfg           *oauth2.Config
	verifier      *gooidc.IDTokenVerifier
	userInfoURL   string
	profileAPIURL string
	profileAPIKey string
	fieldMapping  map[string]string
}

// NewOIDCProvider builds an OIDC/Custom OAuth2 provider from manual endpoints or IssuerURL discovery.
func NewOIDCProvider(ctx context.Context, pc ProviderConfig, redirectURL string) (*OIDCProvider, error) {
	scopes := strings.Fields(strings.ReplaceAll(pc.Scopes, ",", " "))
	if len(scopes) == 0 {
		scopes = []string{gooidc.ScopeOpenID, "email", "profile"}
	}

	var endpoint oauth2.Endpoint
	var verifier *gooidc.IDTokenVerifier
	providerName := strings.TrimSpace(pc.Name)
	if providerName == "" {
		providerName = "oidc"
	}
	authURL := strings.TrimSpace(pc.AuthURL)
	tokenURL := strings.TrimSpace(pc.TokenURL)
	userInfoURL := strings.TrimSpace(pc.UserInfoURL)
	if strings.TrimSpace(pc.IssuerURL) != "" {
		provider, err := gooidc.NewProvider(ctx, strings.TrimSpace(pc.IssuerURL))
		if err != nil {
			return nil, fmt.Errorf("oidc discovery failed: %w", err)
		}
		verifier = provider.Verifier(&gooidc.Config{ClientID: pc.ClientID})
	}
	if authURL != "" && tokenURL != "" {
		endpoint = oauth2.Endpoint{
			AuthURL:  authURL,
			TokenURL: tokenURL,
		}
	} else if strings.TrimSpace(pc.IssuerURL) != "" {
		provider, err := gooidc.NewProvider(ctx, strings.TrimSpace(pc.IssuerURL))
		if err != nil {
			return nil, fmt.Errorf("oidc discovery failed: %w", err)
		}
		endpoint = provider.Endpoint()
		verifier = provider.Verifier(&gooidc.Config{ClientID: pc.ClientID})
		if userInfoURL == "" {
			var disc struct {
				UserInfoEndpoint string `json:"userinfo_endpoint"`
			}
			if provider.Claims(&disc) == nil && disc.UserInfoEndpoint != "" {
				userInfoURL = disc.UserInfoEndpoint
			}
		}
	} else {
		return nil, fmt.Errorf("oidc provider requires either issuer_url or manual auth_url + token_url")
	}

	return &OIDCProvider{
		providerName: providerName,
		cfg: &oauth2.Config{
			ClientID:     pc.ClientID,
			ClientSecret: pc.ClientSecret,
			RedirectURL:  redirectURL,
			Scopes:       scopes,
			Endpoint:     endpoint,
		},
		verifier:      verifier,
		userInfoURL:   userInfoURL,
		profileAPIURL: strings.TrimSpace(pc.ProfileAPIURL),
		profileAPIKey: strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(pc.ProfileAPIKey), "Bearer ")),
		fieldMapping:  pc.FieldMapping,
	}, nil
}

func (o *OIDCProvider) AuthURL(state string, opts ...oauth2.AuthCodeOption) string {
	return o.cfg.AuthCodeURL(state, opts...)
}

func (o *OIDCProvider) AuthURLWithPKCE(state, codeVerifier string) string {
	if codeVerifier == "" {
		return o.AuthURL(state)
	}
	return o.cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(codeVerifier))
}

func (o *OIDCProvider) ExchangeUserWithPKCE(ctx context.Context, code, codeVerifier string) (*ExternalUser, error) {
	return o.ExchangeUser(ctx, code, codeVerifier, "")
}

func (o *OIDCProvider) ExchangeUser(ctx context.Context, code, verifier, nonce string) (*ExternalUser, error) {
	var opts []oauth2.AuthCodeOption
	if verifier != "" {
		opts = append(opts, oauth2.VerifierOption(verifier))
	}
	token, err := o.cfg.Exchange(ctx, code, opts...)
	if err != nil {
		return nil, fmt.Errorf("oidc token exchange: %w", err)
	}

	claimsMap := make(map[string]any)

	// 1. Parse id_token claims.
	//    When OIDC discovery verifier is configured, signature/audience/expiry verification is mandatory (fail-closed).
	//    Unverified JWT payload decoding is only permitted for manual OAuth2/IAM setups without an OIDC verifier.
	if rawIDToken, ok := token.Extra("id_token").(string); ok && rawIDToken != "" {
		if o.verifier != nil {
			idToken, verifyErr := o.verifier.Verify(ctx, rawIDToken)
			if verifyErr != nil {
				return nil, fmt.Errorf("oidc id_token verification failed: %w", verifyErr)
			}
			if nonce != "" && idToken.Nonce != nonce {
				return nil, fmt.Errorf("oidc nonce mismatch")
			}
			if claimErr := idToken.Claims(&claimsMap); claimErr != nil {
				return nil, fmt.Errorf("oidc id_token claims decode failed: %w", claimErr)
			}
			if _, hasSub := claimsMap["sub"]; !hasSub && idToken.Subject != "" {
				claimsMap["sub"] = idToken.Subject
			}
		} else {
			return nil, fmt.Errorf("oidc id_token received without a configured verifier")
		}
	}

	// 1b. Also inspect access_token JWT payload and token response extras for user_id / sub
	//     (needed to interpolate placeholders like /users/{user_id}).
	for _, key := range []string{"user_id", "sub", "student_id", "id", "email"} {
		if _, exists := claimsMap[key]; !exists {
			if v := token.Extra(key); v != nil && valueToString(v) != "" {
				claimsMap[key] = v
			}
		}
	}

	httpClient := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	fetchProfile := func(rawURL, bearer string) {
		resolvedURL := resolveUserInfoURL(rawURL, claimsMap)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolvedURL, nil)
		if err != nil {
			return
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var userInfo map[string]any
		if json.Unmarshal(body, &userInfo) == nil {
			mergeUserInfoClaims(claimsMap, userInfo)
		}
	}

	// 2a. Fetch primary UserInfo endpoint (uses OAuth access_token, or static API key if no separate profile_api_url is set).
	if o.userInfoURL != "" {
		bearer := token.AccessToken
		if o.profileAPIURL == "" && o.profileAPIKey != "" {
			bearer = o.profileAPIKey
		}
		fetchProfile(o.userInfoURL, bearer)
	}

	// 2b. Optional Profile Enrichment API (e.g. KMITL IAM /o/v2/users/email/{email} with static Bearer API key).
	if o.profileAPIURL != "" {
		bearer := o.profileAPIKey
		if bearer == "" {
			bearer = token.AccessToken
		}
		fetchProfile(o.profileAPIURL, bearer)
	}

	// 3. Resolve sub (provider user ID), email, and any custom mapped fields using dot-paths.
	subPath := "sub"
	emailPath := "email"
	if p := strings.TrimSpace(o.fieldMapping["sub"]); p != "" {
		subPath = p
	}
	if p := strings.TrimSpace(o.fieldMapping["email"]); p != "" {
		emailPath = p
	}

	sub := firstNonEmptyClaim(claimsMap, subPath, "id", "user_id", "student_id", "data.id", "sub")
	email := firstNonEmptyClaim(claimsMap, emailPath, "email", "data.email", "emailSecond", "data.emailSecond")
	if email == "" && sub != "" {
		email = sub + "@oidc.local"
	}
	if sub == "" {
		return nil, fmt.Errorf("oidc response missing subject/id claim (%q)", subPath)
	}

	extra := make(map[string]any)
	for targetCol, srcPath := range o.fieldMapping {
		if targetCol == "sub" || targetCol == "email" || strings.TrimSpace(srcPath) == "" {
			continue
		}
		if val := extractJSONPath(claimsMap, srcPath); val != nil {
			extra[targetCol] = val
		}
	}

	var emailVerified *bool
	if evRaw := extractJSONPath(claimsMap, "email_verified | data.email_verified"); evRaw != nil {
		switch ev := evRaw.(type) {
		case bool:
			emailVerified = &ev
		case string:
			if strings.EqualFold(strings.TrimSpace(ev), "true") || strings.TrimSpace(ev) == "1" {
				t := true
				emailVerified = &t
			} else if strings.EqualFold(strings.TrimSpace(ev), "false") || strings.TrimSpace(ev) == "0" {
				f := false
				emailVerified = &f
			}
		}
	}

	return &ExternalUser{
		Provider:       o.providerName,
		ProviderUserID: sub,
		Email:          email,
		EmailVerified:  emailVerified,
		AccessToken:    token.AccessToken,
		ExtraFields:    extra,
		RawClaims:      claimsMap,
	}, nil
}

// decodeJWTPayload decodes the middle JSON payload of a JWT without signature verification
// (used only to extract subject/user_id hints for manual OAuth2 UserInfo URL templates).
func decodeJWTPayload(raw string) map[string]any {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}

// resolveUserInfoURL replaces placeholders like {user_id}, {sub}, {student_id}, or {data.id} in a UserInfo URL.
func resolveUserInfoURL(tmpl string, claims map[string]any) string {
	return urlTemplateRe.ReplaceAllStringFunc(tmpl, func(match string) string {
		key := strings.TrimSuffix(strings.TrimPrefix(match, "{"), "}")
		var val string
		switch key {
		case "user_id":
			val = firstNonEmptyClaim(claims, "user_id", "sub", "id", "student_id")
		case "student_id":
			val = firstNonEmptyClaim(claims, "student_id", "sub", "user_id", "id")
		case "sub":
			val = firstNonEmptyClaim(claims, "sub", "user_id", "id", "student_id")
		case "email":
			val = firstNonEmptyClaim(claims, "email", "preferred_username", "data.email")
		default:
			val = valueToString(extractJSONPath(claims, key))
		}
		if val == "" {
			return match
		}
		return url.PathEscape(val)
	})
}

// mergeUserInfoClaims merges the UserInfo JSON object into claimsMap and also flattens
// a nested "data" object (e.g. KMITL IAM v2 /users/{user_id} responses) while preserving "data.*".
func mergeUserInfoClaims(claimsMap map[string]any, userInfo map[string]any) {
	for k, v := range userInfo {
		claimsMap[k] = v
	}
	if dataMap, ok := userInfo["data"].(map[string]any); ok {
		for k, v := range dataMap {
			claimsMap[k] = v
		}
	}
}

func firstNonEmptyClaim(claims map[string]any, paths ...string) string {
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if v := valueToString(extractJSONPath(claims, p)); v != "" {
			return v
		}
	}
	return ""
}

// extractJSONPath resolves dot-separated paths with optional "|" fallbacks and automatic array traversal,
// e.g. "profile.departmentId | profile.profiles.department.id" or "data.student_profile.0.department".
// Returns the first non-empty resolved value.
func extractJSONPath(root map[string]any, expr string) any {
	for _, v := range extractJSONPathValues(root, expr) {
		if valueToString(v) != "" {
			return v
		}
	}
	return nil
}

// extractJSONPathValues collects all leaf values matched across "|" fallback paths and JSON arrays.
func extractJSONPathValues(root map[string]any, expr string) []any {
	var out []any
	for _, alt := range strings.Split(expr, "|") {
		alt = strings.TrimSpace(alt)
		if alt == "" {
			continue
		}
		rawSegs := strings.Split(alt, ".")
		segs := make([]string, 0, len(rawSegs))
		for _, s := range rawSegs {
			s = strings.TrimSpace(s)
			if s != "" {
				segs = append(segs, s)
			}
		}
		if len(segs) == 0 {
			continue
		}
		out = append(out, walkJSONPath(root, segs)...)
	}
	return out
}

func walkJSONPath(cur any, segs []string) []any {
	if cur == nil {
		return nil
	}
	if len(segs) == 0 {
		if arr, ok := cur.([]any); ok {
			var leaves []any
			for _, item := range arr {
				if item != nil {
					leaves = append(leaves, item)
				}
			}
			return leaves
		}
		return []any{cur}
	}
	seg := segs[0]
	rest := segs[1:]
	switch node := cur.(type) {
	case map[string]any:
		next, ok := node[seg]
		if !ok || next == nil {
			return nil
		}
		return walkJSONPath(next, rest)
	case []any:
		if seg == "*" || seg == "[]" {
			var out []any
			for _, item := range node {
				out = append(out, walkJSONPath(item, rest)...)
			}
			return out
		}
		if idx, err := strconv.Atoi(seg); err == nil {
			if idx < 0 || idx >= len(node) {
				return nil
			}
			return walkJSONPath(node[idx], rest)
		}
		// Implicit array traversal for field names like "profiles.department.id".
		var out []any
		for _, item := range node {
			out = append(out, walkJSONPath(item, segs)...)
		}
		return out
	default:
		return nil
	}
}

func valueToString(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// ErrClaimNotAllowed is returned when an OIDC/IAM user does not satisfy the provider's allowed_claims restrictions.
var ErrClaimNotAllowed = fmt.Errorf("access denied: user does not match allowed claim restrictions")

// CheckAllowedClaims verifies that the user's raw IAM/OIDC claims match every configured allowed_claims rule.
// Each key is a dot-separated JSON path with optional "|" fallbacks and array traversal
// (e.g. "profile.departmentId | profile.profiles.department.id") and the value is a list of permitted values.
func CheckAllowedClaims(allowed map[string][]string, raw map[string]any) error {
	if len(allowed) == 0 {
		return nil
	}
	for path, allowedVals := range allowed {
		path = strings.TrimSpace(path)
		if path == "" || len(allowedVals) == 0 {
			continue
		}
		candidates := extractJSONPathValues(raw, path)
		actuals := make([]string, 0, len(candidates))
		matched := false
		for _, cand := range candidates {
			actual := strings.TrimSpace(valueToString(cand))
			if actual == "" {
				continue
			}
			actuals = append(actuals, actual)
			for _, want := range allowedVals {
				if strings.EqualFold(actual, strings.TrimSpace(want)) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return fmt.Errorf("%w (%s=%q)", ErrClaimNotAllowed, path, strings.Join(actuals, ","))
		}
	}
	return nil
}
