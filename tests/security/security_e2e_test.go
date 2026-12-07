package security_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/cache"
	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/routes"
	"github.com/techasit5415/microbase/internal/services"
	"github.com/techasit5415/microbase/internal/testutil"
)

func setupTestServer(t *testing.T) (*echo.Echo, *cache.SwitchableStore, string) {
	t.Helper()
	pool := testutil.Database(t)
	t.Chdir(t.TempDir())
	store := cache.NewSwitchableStore(cache.NewMemoryStore())
	t.Cleanup(func() {
		middlewares.SetLogPool(nil)
		_ = store.Close()
	})

	origRL := middlewares.GetRateLimitConfig()
	t.Cleanup(func() { middlewares.SetRateLimitConfig(origRL) })
	middlewares.SetRateLimitConfig(middlewares.RateLimitConfig{
		Enabled: true,
		Rules: []middlewares.RateLimitRule{
			{Label: "/api/", MaxRequests: 5000, DurationSec: 60},
		},
	})

	e := echo.New()
	e.IPExtractor = echo.ExtractIPDirect()
	routes.Register(e, pool, store, &config.Config{
		JWTSecret:     "e2e-security-suite-secret-key-0123456789",
		EncryptionKey: "e2e-security-encryption-key-0123456789",
	})

	otp, err := services.GenerateSetupOTP(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	setupBody := fmt.Sprintf(`{"email":"root@sec.local","password":"StrongPassword123!","otp":%q}`, otp)
	req := httptest.NewRequest(http.MethodPost, "/api/superusers/setup", strings.NewReader(setupBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("superuser setup failed: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if data, ok := out["data"].(map[string]any); ok {
		out = data
	}
	adminTok, _ := out["token"].(string)
	if adminTok == "" {
		t.Fatalf("missing superuser token in %v", out)
	}
	return e, store, adminTok
}

func doJSON(t *testing.T, e *echo.Echo, method, path, body, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "198.51.100.10:54321"
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	var parsed map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	if data, ok := parsed["data"].(map[string]any); ok {
		parsed = data
	}
	return rec, parsed
}

// MB-01 & MB-07: Prevent Account Email Takeover, enforce oldPassword for password change, and strip secrets from Webhooks.
func TestMB01_MB07_AuthEmailTakeoverAndWebhookSecretHygiene(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Allow loopback webhooks in test to inspect delivered webhook JSON payload
	t.Setenv("ALLOW_PRIVATE_WEBHOOKS", "true")
	var mu sync.Mutex
	var webhookPayloads []string
	whDone := make(chan struct{}, 4)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		mu.Lock()
		webhookPayloads = append(webhookPayloads, buf.String())
		mu.Unlock()
		select {
		case whDone <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()

	// Create auth collection where users can update their own record
	colSchema := `{
		"name": "customers",
		"type": "auth",
		"fields": [{"name": "display_name", "type": "text"}],
		"api_rules": {
			"create": "public",
			"view": "id = @request.auth.id",
			"update": "id = @request.auth.id"
		}
	}`
	if rec, _ := doJSON(t, e, http.MethodPost, "/api/collections", colSchema, adminTok); rec.Code != http.StatusCreated {
		t.Fatalf("create auth collection: %d %s", rec.Code, rec.Body.String())
	}

	// Register webhook on auth collection "customers"
	whReq := fmt.Sprintf(`{"collection":"customers","event":"*","url":%q}`, sink.URL)
	if rec, _ := doJSON(t, e, http.MethodPost, "/api/webhooks", whReq, adminTok); rec.Code != http.StatusCreated {
		t.Fatalf("create webhook: %d %s", rec.Code, rec.Body.String())
	}

	// Register victim user
	regRec, regData := doJSON(t, e, http.MethodPost, "/api/collections/customers/register",
		`{"email":"victim@sec.local","password":"VictimPassword123","display_name":"Victim"}`, "")
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register victim: %d %s", regRec.Code, regRec.Body.String())
	}
	userTok := regData["token"].(string)
	userID := regData["record"].(map[string]any)["id"].(string)

	// 1. Non-superuser attempting to overwrite email via PATCH /records/:id MUST get 403 Forbidden (MB-01)
	takeoverRec, _ := doJSON(t, e, http.MethodPatch, "/api/collections/customers/records/"+userID,
		`{"email":"attacker@evil.local"}`, userTok)
	if takeoverRec.Code != http.StatusForbidden {
		t.Fatalf("MB-01 regression: expected 403 when user tries to overwrite email directly, got %d: %s", takeoverRec.Code, takeoverRec.Body.String())
	}

	// 2. Non-superuser attempting to change password without oldPassword MUST get 403 Forbidden
	noOldRec, _ := doJSON(t, e, http.MethodPatch, "/api/collections/customers/records/"+userID,
		`{"password":"NewPassword456!"}`, userTok)
	if noOldRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when changing password without oldPassword, got %d", noOldRec.Code)
	}

	// 3. Non-superuser changing password WITH valid oldPassword succeeds AND invalidates old JWT session
	pwRec, _ := doJSON(t, e, http.MethodPatch, "/api/collections/customers/records/"+userID,
		`{"oldPassword":"VictimPassword123","password":"NewPassword456!"}`, userTok)
	if pwRec.Code != http.StatusOK {
		t.Fatalf("expected 200 when changing password with valid oldPassword, got %d: %s", pwRec.Code, pwRec.Body.String())
	}
	<-whDone // wait for webhook delivery

	// Old token must now be invalid because token_key rotated
	staleRec, _ := doJSON(t, e, http.MethodGet, "/api/collections/customers/records/"+userID, "", userTok)
	if staleRec.Code == http.StatusOK {
		t.Fatalf("expected old JWT to be revoked after password rotation, got 200")
	}

	// 4. Webhook payload on auth collection MUST NOT leak password_hash or token_key (MB-07)
	mu.Lock()
	defer mu.Unlock()
	if len(webhookPayloads) == 0 {
		t.Fatal("expected webhook payload to be delivered")
	}
	for _, p := range webhookPayloads {
		if strings.Contains(p, "password_hash") || strings.Contains(p, "token_key") || strings.Contains(p, "argon2id$") {
			t.Fatalf("MB-07 regression: webhook leaked sensitive auth fields: %s", p)
		}
	}
}

// MB-03: Prevent Cross-User File Download (BOLA/IDOR) and revoke File Tokens when session is revoked.
func TestMB03_FileBOLAAccessControlAndFileTokenRevocation(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Create auth collection + private_docs collection where only owner can view records
	_, _ = doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name": "members",
		"type": "auth",
		"fields": [],
		"api_rules": {"create": "public", "view": "id = @request.auth.id"}
	}`, adminTok)

	_, _ = doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name": "private_docs",
		"fields": [
			{"name": "owner", "type": "text", "required": true},
			{"name": "doc", "type": "file"}
		],
		"api_rules": {
			"create": "owner = @request.auth.id",
			"view": "owner = @request.auth.id",
			"list": "owner = @request.auth.id"
		}
	}`, adminTok)

	_, aliceData := doJSON(t, e, http.MethodPost, "/api/collections/members/register", `{"email":"alice@sec.local","password":"Password123!"}`, "")
	aliceTok := aliceData["token"].(string)
	aliceID := aliceData["record"].(map[string]any)["id"].(string)

	_, bobData := doJSON(t, e, http.MethodPost, "/api/collections/members/register", `{"email":"bob@sec.local","password":"Password123!"}`, "")
	bobTok := bobData["token"].(string)

	// Alice uploads a confidential file
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "secret_tax.txt")
	_, _ = fw.Write([]byte("ALICE_TOP_SECRET_TAX_RETURN"))
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/files", &buf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upRec := httptest.NewRecorder()
	e.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("alice upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upOut map[string]any
	_ = json.Unmarshal(upRec.Body.Bytes(), &upOut)
	if d, ok := upOut["data"].(map[string]any); ok {
		upOut = d
	}
	filename := upOut["filename"].(string)

	// Alice attaches the file to her private_docs record
	docRec, _ := doJSON(t, e, http.MethodPost, "/api/collections/private_docs/records",
		fmt.Sprintf(`{"owner":%q,"doc":%q}`, aliceID, filename), aliceTok)
	if docRec.Code != http.StatusCreated {
		t.Fatalf("alice create private_docs failed: %d %s", docRec.Code, docRec.Body.String())
	}

	// 1. Alice can download her own file -> 200
	aGet, _ := doJSON(t, e, http.MethodGet, "/api/files/"+filename, "", aliceTok)
	if aGet.Code != http.StatusOK {
		t.Fatalf("expected Alice to access her own file (200), got %d", aGet.Code)
	}

	// 2. Bob (authenticated different user) attempting to download Alice's file MUST get 403 Forbidden (MB-03 BOLA fix)
	bGet, _ := doJSON(t, e, http.MethodGet, "/api/files/"+filename, "", bobTok)
	if bGet.Code != http.StatusForbidden {
		t.Fatalf("MB-03 regression: Bob accessed Alice's private file! expected 403, got %d", bGet.Code)
	}

	// 3. Alice generates a short-lived file token, then Alice's account is deleted -> file token must be rejected
	_, ftData := doJSON(t, e, http.MethodPost, "/api/files/token", `{}`, aliceTok)
	fileToken := ftData["token"].(string)

	delRec, _ := doJSON(t, e, http.MethodDelete, "/api/collections/members/records/"+aliceID, "", adminTok)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete alice failed: %d", delRec.Code)
	}
	revokedGet, _ := doJSON(t, e, http.MethodGet, "/api/files/"+filename+"?token="+url.QueryEscape(fileToken), "", "")
	if revokedGet.Code == http.StatusOK {
		t.Fatal("MB-03 regression: file token remained valid after user account was deleted")
	}
}

// MB-04: Prevent OIDC Pre-Account Takeover via unverified email & verify multiple new OAuth users get unique token_key.
func TestMB04_OIDCPreAccountTakeoverAndTokenKeyUniqueness(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Create auth collection and set it as AppSettings.AuthCollection
	_, _ = doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name": "app_users",
		"type": "auth",
		"fields": [],
		"api_rules": {"create": "public"}
	}`, adminTok)

	// Victim registers with password first
	regRec, _ := doJSON(t, e, http.MethodPost, "/api/collections/app_users/register",
		`{"email":"ceo@company.local","password":"CeoStrongPassword123!"}`, "")
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register victim: %d", regRec.Code)
	}

	// Mock OIDC provider whose userinfo response can be controlled per test case
	var currentSub, currentEmail string
	var currentVerified any // bool or nil
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			// Verify PKCE code_verifier is sent during token exchange
			_ = r.ParseForm()
			if r.FormValue("code_verifier") == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"missing_pkce_verifier"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-123", "token_type": "Bearer"})
		case "/userinfo":
			payload := map[string]any{"sub": currentSub, "email": currentEmail}
			if currentVerified != nil {
				payload["email_verified"] = currentVerified
			}
			_ = json.NewEncoder(w).Encode(payload)
		}
	}))
	defer idp.Close()

	_, _ = doJSON(t, e, http.MethodPut, "/api/settings/app", `{
		"app_name": "Microbase",
		"app_url": "http://localhost:5415",
		"auth_collection": "app_users",
		"batch": {"enabled": true, "max_requests": 10, "timeout": 5}
	}`, adminTok)

	_, _ = doJSON(t, e, http.MethodPut, "/api/oauth/providers/oidc", fmt.Sprintf(`{
		"enabled": true,
		"client_id": "cid",
		"client_secret": "csec",
		"auth_url": %q,
		"token_url": %q,
		"userinfo_url": %q
	}`, idp.URL+"/authorize", idp.URL+"/token", idp.URL+"/userinfo"), adminTok)

	runOAuthFlow := func() *httptest.ResponseRecorder {
		startRec, _ := doJSON(t, e, http.MethodGet, "/api/auth/oauth/oidc", "", "")
		loc, _ := url.Parse(startRec.Header().Get("Location"))
		if loc.Query().Get("code_challenge_method") != "S256" {
			t.Fatalf("expected PKCE S256 challenge in AuthURL, got %s", loc.String())
		}
		state := loc.Query().Get("state")
		cbRec, _ := doJSON(t, e, http.MethodGet, "/api/auth/oauth/oidc/callback?code=ok&state="+state, "", "")
		return cbRec
	}

	// 1. Attacker logs in via OIDC with victim's email ("ceo@company.local") WITHOUT email_verified=true -> MUST FAIL
	currentSub = "evil-sub-1"
	currentEmail = "ceo@company.local"
	currentVerified = false
	if cbRec := runOAuthFlow(); cbRec.Code == http.StatusOK {
		t.Fatalf("MB-04 regression: unverified OIDC email took over existing password account!")
	}

	// Also when email_verified claim is omitted completely -> MUST NOT silently hijack existing password account
	currentVerified = nil
	if cbRec := runOAuthFlow(); cbRec.Code == http.StatusOK {
		t.Fatalf("MB-04 regression: OIDC response without email_verified hijacked existing password account!")
	}

	// 2. Two brand-new OAuth users can sign in consecutively without colliding on UNIQUE token_key=''
	currentVerified = true
	currentSub = "new-oauth-1"
	currentEmail = "oauth1@company.local"
	if cb1 := runOAuthFlow(); cb1.Code != http.StatusOK {
		t.Fatalf("first new OAuth user failed: %d %s", cb1.Code, cb1.Body.String())
	}

	currentSub = "new-oauth-2"
	currentEmail = "oauth2@company.local"
	if cb2 := runOAuthFlow(); cb2.Code != http.StatusOK {
		t.Fatalf("MB-04 regression: second new OAuth user failed (token_key collision): %d %s", cb2.Code, cb2.Body.String())
	}
}

// MB-05: Superuser login alias routes share the strict rate-limit bucket, and Batch respects MaxRequests.
func TestMB05_SuperuserLoginAliasesShareRateLimitAndBatchMaxRequests(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	middlewares.SetRateLimitConfig(middlewares.RateLimitConfig{
		Enabled: true,
		Rules: []middlewares.RateLimitRule{
			{Label: "/api/superusers/login", MaxRequests: 3, DurationSec: 60},
			{Label: "/api/", MaxRequests: 100, DurationSec: 60},
		},
	})

	// Hit 3 different superuser login alias endpoints from the same IP; the 4th attempt MUST be 429 RATE_LIMITED
	aliases := []string{
		"/api/superusers/login",
		"/api/collections/_superusers/auth-with-password",
		"/api/admins/auth-with-password",
		"/api/admins/auth-with-password",
	}
	for i, path := range aliases {
		rec, _ := doJSON(t, e, http.MethodPost, path, `{"email":"root@sec.local","password":"wrong"}`, "")
		if i < 3 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d on %s expected 401, got %d", i+1, path, rec.Code)
		}
		if i == 3 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("MB-05 regression: 4th attempt across login aliases bypassed rate limit! got %d", rec.Code)
		}
	}

	// Lower Batch.MaxRequests to 2 in AppSettings and verify batch of 3 requests is rejected with 400
	_, _ = doJSON(t, e, http.MethodPut, "/api/settings/app", `{
		"app_name": "Microbase",
		"batch": {"enabled": true, "max_requests": 2, "timeout": 5}
	}`, adminTok)

	batchRec, _ := doJSON(t, e, http.MethodPost, "/api/batch", `{
		"requests": [
			{"method": "GET", "url": "/api/auth/methods"},
			{"method": "GET", "url": "/api/auth/methods"},
			{"method": "GET", "url": "/api/auth/methods"}
		]
	}`, adminTok)
	if batchRec.Code != http.StatusBadRequest {
		t.Fatalf("MB-05 regression: expected batch > max_requests (2) rejected with 400, got %d: %s", batchRec.Code, batchRec.Body.String())
	}
}

// MB-11..MB-13: Register enforces custom field constraints & required fields, and SSE Realtime terminates immediately on session revocation.
func TestMB11_MB13_RegisterConstraintsAndRealtimeSessionRevocation(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Auth collection with a restricted select field ("plan": ["free", "trial"]) and required text field ("org_code")
	_, _ = doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name": "tenants",
		"type": "auth",
		"fields": [
			{"name": "plan", "type": "select", "values": ["free", "trial"], "required": true},
			{"name": "org_code", "type": "text", "pattern": "^[A-Z]{3,8}$", "required": true}
		],
		"api_rules": {
			"create": "public",
			"view": "id = @request.auth.id",
			"list": "id = @request.auth.id"
		}
	}`, adminTok)

	// 1. Attempting to self-register with unlisted select option "enterprise" MUST be rejected (400)
	badPlanRec, _ := doJSON(t, e, http.MethodPost, "/api/collections/tenants/register",
		`{"email":"u1@sec.local","password":"Password123!","plan":"enterprise","org_code":"ACME"}`, "")
	if badPlanRec.Code != http.StatusBadRequest {
		t.Fatalf("expected /register to reject unlisted select value 'enterprise' (400), got %d: %s", badPlanRec.Code, badPlanRec.Body.String())
	}

	// 2. Attempting to self-register with invalid regex pattern MUST be rejected (400)
	badPatRec, _ := doJSON(t, e, http.MethodPost, "/api/collections/tenants/register",
		`{"email":"u1@sec.local","password":"Password123!","plan":"free","org_code":"bad_123"}`, "")
	if badPatRec.Code != http.StatusBadRequest {
		t.Fatalf("expected /register to reject invalid regex pattern (400), got %d: %s", badPatRec.Code, badPatRec.Body.String())
	}

	// 3. Valid registration succeeds (201)
	okRegRec, okRegData := doJSON(t, e, http.MethodPost, "/api/collections/tenants/register",
		`{"email":"u1@sec.local","password":"Password123!","plan":"free","org_code":"ACME"}`, "")
	if okRegRec.Code != http.StatusCreated {
		t.Fatalf("expected valid /register to succeed (201), got %d: %s", okRegRec.Code, okRegRec.Body.String())
	}
	userTok := okRegData["token"].(string)
	userID := okRegData["record"].(map[string]any)["id"].(string)

	// 4. Open SSE stream as user, then revoke user's session (admin resets password -> rotates token_key),
	//    then trigger an event: the open SSE stream must detect revocation and terminate without delivering the event!
	_, _ = doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name": "alerts",
		"fields": [{"name": "msg", "type": "text"}],
		"api_rules": {"view": "auth", "list": "auth"}
	}`, adminTok)

	srv := httptest.NewServer(e)
	defer srv.Close()

	sseResp, err := http.Get(srv.URL + "/api/realtime?collection=alerts&token=" + url.QueryEscape(userTok))
	if err != nil {
		t.Fatalf("connect SSE failed: %v", err)
	}
	defer sseResp.Body.Close()

	// Rotate user's password as superuser (invalidating userTok's token_key in DB)
	rotRec, _ := doJSON(t, e, http.MethodPatch, "/api/collections/tenants/records/"+userID,
		`{"password":"RotatedPassword999!"}`, adminTok)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("superuser password reset failed: %d %s", rotRec.Code, rotRec.Body.String())
	}

	// Create a new alert record — SSE handler will wake up on event, re-verify session, fail, and close the stream
	_, _ = doJSON(t, e, http.MethodPost, "/api/collections/alerts/records", `{"msg":"TOP_SECRET_AFTER_REVOKE"}`, adminTok)

	streamOut := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(sseResp.Body)
		streamOut <- buf.String()
	}()

	select {
	case body := <-streamOut:
		if strings.Contains(body, "TOP_SECRET_AFTER_REVOKE") {
			t.Fatalf("SSE delivered event after session revocation: %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected SSE stream to terminate promptly upon session revocation")
	}
}
