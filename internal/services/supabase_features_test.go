package services

import (
	"strings"
	"testing"
	"time"

	"github.com/techasit5415/microbase/internal/models"
)

func TestValidateRPCIdentifierSecurity(t *testing.T) {
	valid := [][2]string{
		{"public", "get_room_stats"},
		{"booking", "checkout_room_v2"},
	}
	for _, tc := range valid {
		if err := ValidateRPCIdentifier(tc[0], tc[1]); err != nil {
			t.Fatalf("expected valid %v, got %v", tc, err)
		}
	}

	blocked := [][2]string{
		{"pg_catalog", "pg_read_file"},
		{"information_schema", "tables"},
		{"public", "pg_terminate_backend"},
		{"public", "lo_import"},
		{"public", "fn; DROP TABLE users;--"},
		{"public", ""},
	}
	for _, tc := range blocked {
		if err := ValidateRPCIdentifier(tc[0], tc[1]); err == nil {
			t.Fatalf("expected blocked %v, but succeeded", tc)
		}
	}
}

func TestCheckRPCAccess(t *testing.T) {
	user := &AuthClaims{Collection: "users", RecordID: "u1", Role: "user"}
	super := &AuthClaims{UserID: "s1", Role: "superuser"}

	if err := CheckRPCAccess("locked", nil); err == nil {
		t.Fatal("locked rpc should deny anon")
	}
	if err := CheckRPCAccess("locked", user); err == nil {
		t.Fatal("locked rpc should deny normal user")
	}
	if err := CheckRPCAccess("locked", super); err != nil {
		t.Fatalf("superuser should bypass locked rpc, got %v", err)
	}
	if err := CheckRPCAccess("auth", nil); err == nil {
		t.Fatal("auth rpc should deny anon")
	}
	if err := CheckRPCAccess("auth", user); err != nil {
		t.Fatalf("auth rpc should allow user, got %v", err)
	}
	if err := CheckRPCAccess("public", nil); err != nil {
		t.Fatalf("public rpc should allow anon, got %v", err)
	}
}

func TestBucketKeyAndMIMESecurity(t *testing.T) {
	if _, err := ValidateBucketObjectKey("../../etc/passwd"); err == nil {
		t.Fatal("path traversal must be blocked")
	}
	if _, err := ValidateBucketObjectKey("folder\\..\\secret.txt"); err == nil {
		t.Fatal("windows path traversal must be blocked")
	}
	if _, err := ValidateBucketObjectKey("bad\x00name.png"); err == nil {
		t.Fatal("null byte must be blocked")
	}
	k, err := ValidateBucketObjectKey("/avatars/u1/pic.png")
	if err != nil || k != "avatars/u1/pic.png" {
		t.Fatalf("expected normalized key, got %q err=%v", k, err)
	}

	if err := CheckBucketMIME([]string{"image/*", "application/pdf"}, "image/png"); err != nil {
		t.Fatalf("expected image/png allowed, got %v", err)
	}
	if err := CheckBucketMIME([]string{"image/*"}, "text/html; charset=utf-8"); err == nil {
		t.Fatal("expected text/html blocked for image-only bucket")
	}
}

func TestVisibleRecordPocketBaseAliasesAndPrivacy(t *testing.T) {
	now := time.Now().UTC()
	col := &models.Collection{
		ID:   7,
		Name: "users",
		Type: "auth",
		Fields: []models.FieldDef{
			{Name: "secret_note", Type: "text", Hidden: true},
			{Name: "name", Type: "text"},
		},
	}
	rec := models.Record{
		"id":               "u1",
		"email":            "u1@example.com",
		"email_visibility": false,
		"password_hash":    "hash",
		"token_key":        "tk",
		"secret_note":      "top-secret",
		"name":             "Alice",
		"created_at":       now,
		"updated_at":       now,
	}
	out := VisibleRecord(col, nil, rec)
	if _, ok := out["password_hash"]; ok {
		t.Fatal("password_hash must never be exposed")
	}
	if _, ok := out["secret_note"]; ok {
		t.Fatal("hidden field must not be exposed to non-superuser")
	}
	if _, ok := out["email"]; ok {
		t.Fatal("private email must not be exposed to anon")
	}
	if out["created"] != now || out["updated"] != now || out["collectionName"] != "users" || out["collectionId"] != "7" {
		t.Fatalf("expected PB aliases on VisibleRecord, got %+v", out)
	}
}

func TestGenerateTypeScriptTypes(t *testing.T) {
	ts := GenerateTypeScriptTypes([]models.Collection{
		{
			Name: "bookings",
			Type: "base",
			Fields: []models.FieldDef{
				{Name: "title", Type: "text", Required: true},
				{Name: "status", Type: "select", Values: []string{"pending", "approved"}, MaxSelect: 1},
				{Name: "embedding", Type: "vector"},
			},
		},
	})
	for _, want := range []string{
		"export interface BookingsRecord extends BaseRecord",
		`title: string;`,
		`status?: "pending" | "approved";`,
		`embedding?: number[];`,
		`bookings: BookingsRecord;`,
	} {
		if !strings.Contains(ts, want) {
			t.Fatalf("generated TS missing %q:\n%s", want, ts)
		}
	}
}
