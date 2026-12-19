package services

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/models"
)

func TestOAuthRedirectAllowlist(t *testing.T) {
	orig := GetCachedAppSettings()
	defer SetCachedAppSettings(orig)

	cfg := DefaultAppSettings()
	cfg.AppURL = "https://app.example.com"
	SetCachedAppSettings(cfg)

	if isAllowedRedirectURL("https://evil.attacker.com/cb") {
		t.Fatalf("expected untrusted redirect_to origin to be rejected")
	}
	if !isAllowedRedirectURL("https://app.example.com/auth/callback") {
		t.Fatalf("expected AppURL origin to be allowed")
	}
}

func TestFilterParserBlocksSensitiveColumnsAndSystemTables(t *testing.T) {
	allowed := map[string]models.FieldDef{
		"author": {Name: "author", Type: "relation", CollectionName: "users"},
	}
	claims := &AuthClaims{UserID: "1", Role: "user"}

	blocked := []string{
		`@request.auth.password_hash ~ "argon2"`,
		`@request.auth.token_key ~ "a"`,
		`@request.auth._superusers.email ~ "a"`,
		`author.password_hash ~ "argon2"`,
		`author.token_key ~ "a"`,
	}

	for _, expr := range blocked {
		if _, _, _, err := ParseFilterToSQLForTable("posts", expr, allowed, claims, nil, 1); err == nil {
			t.Fatalf("expected sensitive filter %q to be rejected", expr)
		}
	}
}

func TestVisibleRecordEnforcesEmailVisibility(t *testing.T) {
	col := &models.Collection{Name: "users", Type: "auth"}
	recHidden := models.Record{"id": "10", "email": "alice@example.com", "email_visibility": false, "password_hash": "secret"}
	recPublic := models.Record{"id": "10", "email": "alice@example.com", "email_visibility": true}

	// Other user cannot see email when email_visibility=false
	outOther := VisibleRecord(col, &AuthClaims{UserID: "99", Role: "user"}, recHidden)
	if _, ok := outOther["email"]; ok {
		t.Fatalf("expected private email hidden from other user")
	}
	if _, ok := outOther["password_hash"]; ok {
		t.Fatalf("expected password_hash stripped")
	}

	// Owner can see own email
	outOwner := VisibleRecord(col, &AuthClaims{UserID: "10", Collection: col.Name, Role: "user"}, recHidden)
	if outOwner["email"] != "alice@example.com" {
		t.Fatalf("expected owner to see own email")
	}
	if _, ok := VisibleRecord(col, &AuthClaims{Collection: "other", RecordID: "10"}, recHidden)["email"]; ok {
		t.Fatal("different collection saw private email")
	}

	// Superuser can see email
	outSuper := VisibleRecord(col, &AuthClaims{UserID: "1", Role: "superuser"}, recHidden)
	if outSuper["email"] != "alice@example.com" {
		t.Fatalf("expected superuser to see email")
	}

	// Other user can see email when email_visibility=true
	outPub := VisibleRecord(col, &AuthClaims{UserID: "99", Role: "user"}, recPublic)
	if outPub["email"] != "alice@example.com" {
		t.Fatalf("expected public email visible when email_visibility=true")
	}
}

func TestQueryCannotFilterHiddenAuthFields(t *testing.T) {
	col := &models.Collection{Name: "accounts", Type: "auth", Fields: []models.FieldDef{{Name: "secret", Type: "text", Hidden: true}}, APIRules: map[string]string{"list": "public"}}
	allowed := allowedFieldMap(col)
	delete(allowed, "secret")
	delete(allowed, "email")
	for _, filter := range []string{`secret = "x"`, `email = "x"`, `@request.auth.secret = "x"`} {
		_, _, _, err := buildWhereClause(col, models.ListOptions{FilterExpr: filter}, allowed)
		if err == nil {
			t.Errorf("filter %q accepted", filter)
		}
	}
}

func TestSSRFBlocksPrivateAndMetadataIPs(t *testing.T) {
	blockedIPs := []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "172.16.0.1", "192.168.1.1", "::1", "0.0.0.0"}
	for _, s := range blockedIPs {
		if !isBlockedSSRFIP(net.ParseIP(s)) {
			t.Fatalf("expected IP %s to be blocked", s)
		}
	}
	if isBlockedSSRFIP(net.ParseIP("93.184.216.34")) {
		t.Fatalf("expected public IP 93.184.216.34 to be allowed")
	}
}

func TestRealClientIPIgnoresSpoofedHeadersWhenTrustedProxyDisabled(t *testing.T) {
	orig := GetCachedAppSettings()
	defer SetCachedAppSettings(orig)

	cfg := DefaultAppSettings()
	cfg.TrustedProxy.Enabled = false
	SetCachedAppSettings(cfg)

	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/api/auth/login", nil)
	req.RemoteAddr = "203.0.113.5:54321"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("X-Real-IP", "127.0.0.1")
	c := e.NewContext(req, httptest.NewRecorder())

	if got := RealClientIP(c); got != "203.0.113.5" {
		t.Fatalf("expected direct peer IP 203.0.113.5 when TrustedProxy disabled, got %q", got)
	}

	cfg.TrustedProxy.Enabled = true
	cfg.TrustedProxy.Headers = []string{"X-Forwarded-For"}
	SetCachedAppSettings(cfg)
	// Direct peer 203.0.113.5 is not a trusted proxy, so spoofed header must be ignored.
	if got := RealClientIP(c); got != "203.0.113.5" {
		t.Fatalf("expected direct peer IP 203.0.113.5 from untrusted peer, got %q", got)
	}

	// From a trusted proxy peer, parse right-to-left so leftmost spoofed IP is ignored.
	reqProxy := httptest.NewRequest(http.MethodGet, "/api/auth/login", nil)
	reqProxy.RemoteAddr = "10.0.0.5:54321"
	reqProxy.Header.Set("X-Forwarded-For", "127.0.0.1, 203.0.113.50")
	cProxy := e.NewContext(reqProxy, httptest.NewRecorder())
	if got := RealClientIP(cProxy); got != "203.0.113.50" {
		t.Fatalf("expected real client IP 203.0.113.50 from trusted proxy, got %q", got)
	}
}

func TestBuildPGToolCommandUsesEnvNotArgs(t *testing.T) {
	cmd := BuildPGToolCommand(context.Background(), "pg_dump", "postgres://mbuser:s3cr3tPass@db.internal:5433/mydb?sslmode=require", "-f", "out.sql")
	for _, arg := range cmd.Args {
		if strings.Contains(arg, "s3cr3tPass") {
			t.Fatalf("password leaked into CLI args: %v", cmd.Args)
		}
	}
	foundPass := false
	for _, env := range cmd.Env {
		if env == "PGPASSWORD=s3cr3tPass" {
			foundPass = true
		}
	}
	if !foundPass {
		t.Fatalf("expected PGPASSWORD in cmd.Env")
	}
}

func TestEncryptDecryptSecretAtRest(t *testing.T) {
	defer SetEncryptionKey("")

	// Without key, EncryptSecret passes through plaintext (encryption at rest is opt-in via ENCRYPTION_KEY).
	SetEncryptionKey("")
	plain, err := EncryptSecret("my-smtp-pass")
	if err != nil || plain != "my-smtp-pass" {
		t.Fatalf("expected plaintext passthrough without key, got %q err=%v", plain, err)
	}

	// With key, secret is encrypted with enc:v1: prefix and decrypts back identically
	SetEncryptionKey("super-strong-master-encryption-key-32bytes")
	enc, err := EncryptSecret("my-smtp-pass")
	if err != nil {
		t.Fatalf("EncryptSecret failed: %v", err)
	}
	if !strings.HasPrefix(enc, "enc:v1:") || strings.Contains(enc, "my-smtp-pass") {
		t.Fatalf("expected encrypted enc:v1: ciphertext, got %q", enc)
	}
	dec, err := DecryptSecret(enc)
	if err != nil || dec != "my-smtp-pass" {
		t.Fatalf("DecryptSecret mismatch: got %q err=%v", dec, err)
	}

	// Backwards compatibility: unencrypted legacy plaintext still decrypts cleanly
	legacy, err := DecryptSecret("legacy-plaintext-secret")
	if err != nil || legacy != "legacy-plaintext-secret" {
		t.Fatalf("expected legacy plaintext passthrough, got %q err=%v", legacy, err)
	}

	// Wrong key must return an explicit error (fail-closed)
	SetEncryptionKey("wrong-key")
	if _, err := DecryptSecret(enc); err == nil {
		t.Fatalf("expected decrypt failure with wrong key")
	}

	// Missing key must return ErrEncryptionKeyRequired
	SetEncryptionKey("")
	if _, err := DecryptSecret(enc); err != ErrEncryptionKeyRequired {
		t.Fatalf("expected ErrEncryptionKeyRequired, got %v", err)
	}
}

func TestUpdaterSemverAndExecutableCheck(t *testing.T) {
	if CompareSemver("v0.12.15", "v0.12.14") != 1 {
		t.Fatalf("expected v0.12.15 > v0.12.14")
	}
	if CompareSemver("v0.12.14", "v0.12.14") != 0 {
		t.Fatalf("expected v0.12.14 == v0.12.14")
	}
	if CompareSemver("v0.12.13", "v0.12.14") != -1 {
		t.Fatalf("expected v0.12.13 < v0.12.14")
	}
	if !looksLikeExecutable([]byte{0x7f, 'E', 'L', 'F', 0x02}) {
		t.Fatalf("expected ELF header accepted")
	}
	if !looksLikeExecutable([]byte{'M', 'Z', 0x90, 0x00}) {
		t.Fatalf("expected PE/MZ header accepted")
	}
	if looksLikeExecutable([]byte("<!DOCTYPE html>")) {
		t.Fatalf("expected HTML payload rejected as executable")
	}
}
