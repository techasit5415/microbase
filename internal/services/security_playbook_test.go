package services

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/techasit5415/microbase/internal/models"
)

func TestSanitizePublishedRecordStripsAuthSecrets(t *testing.T) {
	raw := models.Record{
		"id":            "u123",
		"email":         "alice@example.com",
		"password_hash": "argon2id$salt$secret",
		"token_key":     "supersecrettokenkey",
		"nickname":      "Alice",
	}
	cleaned, ok := sanitizePublishedRecord(nil, raw).(models.Record)
	if !ok {
		t.Fatalf("expected models.Record, got %T", sanitizePublishedRecord(nil, raw))
	}
	if _, exists := cleaned["password_hash"]; exists {
		t.Fatal("password_hash leaked in published record")
	}
	if _, exists := cleaned["token_key"]; exists {
		t.Fatal("token_key leaked in published record")
	}
	if cleaned["nickname"] != "Alice" {
		t.Fatalf("expected nickname preserved, got %v", cleaned["nickname"])
	}
}

func TestServerSideFieldConstraintsEnforcement(t *testing.T) {
	// 1. Select field rejects unlisted choice (MB-08)
	selectField := models.FieldDef{
		Name:   "role",
		Type:   "select",
		Values: []string{"member", "guest"},
	}
	if _, err := coerceInputValue(selectField, "member"); err != nil {
		t.Fatalf("expected valid select choice allowed, got %v", err)
	}
	if _, err := coerceInputValue(selectField, "admin"); err == nil {
		t.Fatal("expected unlisted select choice 'admin' to be rejected")
	}

	// 2. Text pattern & length constraints
	minLen, maxLen := 3.0, 10.0
	textField := models.FieldDef{
		Name:     "code",
		Type:     "text",
		Required: true,
		Min:      &minLen,
		Max:      &maxLen,
		Pattern:  `^[A-Z0-9]+$`,
	}
	if _, err := coerceInputValue(textField, "AB"); err == nil {
		t.Fatal("expected short text < min rejected")
	}
	if _, err := coerceInputValue(textField, "bad_lower"); err == nil {
		t.Fatal("expected regex mismatch rejected")
	}
	if _, err := coerceInputValue(textField, "ABC123"); err != nil {
		t.Fatalf("expected valid code allowed, got %v", err)
	}

	// 3. Number OnlyInt & bounds
	minNum, maxNum := 1.0, 100.0
	numField := models.FieldDef{
		Name:    "qty",
		Type:    "number",
		OnlyInt: true,
		Min:     &minNum,
		Max:     &maxNum,
	}
	if _, err := coerceInputValue(numField, 12.5); err == nil {
		t.Fatal("expected non-integer rejected when OnlyInt=true")
	}
	if _, err := coerceInputValue(numField, 0.0); err == nil {
		t.Fatal("expected < min number rejected")
	}
	if _, err := coerceInputValue(numField, 42.0); err != nil {
		t.Fatalf("expected valid integer allowed, got %v", err)
	}

	// 4. Email OnlyDomains / ExceptDomains
	emailField := models.FieldDef{
		Name:        "work_email",
		Type:        "email",
		OnlyDomains: []string{"company.com"},
	}
	if _, err := coerceInputValue(emailField, "bob@attacker.com"); err == nil {
		t.Fatal("expected disallowed email domain rejected")
	}
	if _, err := coerceInputValue(emailField, "bob@company.com"); err != nil {
		t.Fatalf("expected allowed email domain accepted, got %v", err)
	}
}

func TestFilterContainsEscapesUnderscoreWildcard(t *testing.T) {
	allowed := map[string]models.FieldDef{
		"code": {Name: "code", Type: "text"},
	}
	sqlExpr, args, _, err := ParseFilterToSQL(`code ~ "a_b"`, allowed, nil, 1)
	if err != nil {
		t.Fatalf("ParseFilterToSQL failed: %v", err)
	}
	if !strings.Contains(sqlExpr, `ESCAPE '\'`) {
		t.Fatalf("expected ESCAPE '\\' in ILIKE SQL, got %s", sqlExpr)
	}
	if len(args) != 1 || args[0] != `%a\_b%` {
		t.Fatalf("expected escaped underscore argument %%a\\_b%%, got %v", args)
	}
}

func TestUpdaterEd25519ChecksumSignatureVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	manifest := []byte("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  microbase_1.0.0_linux_amd64.zip\n")
	sig := ed25519.Sign(priv, manifest)
	sigHex := hex.EncodeToString(sig)

	if err := VerifyEd25519ChecksumSignature(pub, manifest, sigHex); err != nil {
		t.Fatalf("expected valid Ed25519 signature accepted, got %v", err)
	}
	tampered := []byte("0000000000000000000000000000000000000000000000000000000000000000  microbase_1.0.0_linux_amd64.zip\n")
	if err := VerifyEd25519ChecksumSignature(pub, tampered, sigHex); err == nil {
		t.Fatal("expected tampered manifest rejected by Ed25519 verification")
	}
}
