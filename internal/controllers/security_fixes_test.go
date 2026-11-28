package controllers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/services"
	"github.com/techasit5415/microbase/internal/storage"
)

func TestValidateSQLBackupForRestoreBlocksMetaCommands(t *testing.T) {
	dir := t.TempDir()

	validSQL := `-- pg_dump sample
CREATE TABLE items (id INT, name TEXT);
COPY public.items (id, name) FROM stdin;
1	hello
2	\not_a_metacommand_inside_copy_data
\.
INSERT INTO items VALUES (3, 'ok');
`
	validPath := filepath.Join(dir, "valid.sql")
	if err := os.WriteFile(validPath, []byte(validSQL), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSQLBackupForRestore(validPath); err != nil {
		t.Fatalf("expected valid dump to pass, got error: %v", err)
	}

	maliciousCases := []struct {
		name string
		sql  string
	}{
		{"shell_exec", "SELECT 1;\n\\! whoami\n"},
		{"include_file", "\\i /etc/passwd\n"},
		{"copy_program_sql", "COPY items FROM PROGRAM 'id';\n"},
		{"psql_copy_meta", "\\copy items FROM PROGRAM 'id'\n"},
		{"psql_output", "\\o /tmp/pwn\nSELECT 1;\n"},
	}

	for _, tc := range maliciousCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".sql")
			if err := os.WriteFile(p, []byte(tc.sql), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := validateSQLBackupForRestore(p); err == nil {
				t.Fatalf("expected %s to be rejected, but it passed", tc.name)
			}
		})
	}
}

func TestGetAppSettingsMasksSecurityConfigForPublic(t *testing.T) {
	orig := services.GetCachedAppSettings()
	defer services.SetCachedAppSettings(orig)

	cfg := services.DefaultAppSettings()
	cfg.SuperuserIPs = services.SuperuserIPSettings{Enabled: true, AllowedIPs: []string{"10.0.0.5"}}
	cfg.TrustedProxy = services.TrustedProxySettings{Enabled: true, Headers: []string{"X-Custom-IP"}}
	services.SetCachedAppSettings(cfg)

	ctrl := NewOpsController(nil, t.TempDir())
	e := echo.New()

	// Public caller must NOT receive SuperuserIPs or TrustedProxy config
	req := httptest.NewRequest(http.MethodGet, "/api/settings/app", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	if err := ctrl.GetAppSettings(c); err != nil {
		t.Fatal(err)
	}
	var pubOut services.AppSettings
	if err := json.Unmarshal(rec.Body.Bytes(), &pubOut); err != nil {
		t.Fatal(err)
	}
	if len(pubOut.SuperuserIPs.AllowedIPs) != 0 || pubOut.SuperuserIPs.Enabled {
		t.Fatalf("expected superuser_ips hidden for public, got %+v", pubOut.SuperuserIPs)
	}
	if len(pubOut.TrustedProxy.Headers) != 0 || pubOut.TrustedProxy.Enabled {
		t.Fatalf("expected trusted_proxy hidden for public, got %+v", pubOut.TrustedProxy)
	}

	// Superuser caller receives full config
	req2 := httptest.NewRequest(http.MethodGet, "/api/settings/app", nil)
	rec2 := httptest.NewRecorder()
	c2 := e.NewContext(req2, rec2)
	c2.Set("auth_claims", &services.AuthClaims{UserID: "1", Role: "superuser"})
	if err := ctrl.GetAppSettings(c2); err != nil {
		t.Fatal(err)
	}
	var adminOut services.AppSettings
	if err := json.Unmarshal(rec2.Body.Bytes(), &adminOut); err != nil {
		t.Fatal(err)
	}
	if !adminOut.SuperuserIPs.Enabled || len(adminOut.SuperuserIPs.AllowedIPs) != 1 {
		t.Fatalf("expected superuser_ips visible for superuser, got %+v", adminOut.SuperuserIPs)
	}
}

func TestMaskRedisURLAndDBConnValidation(t *testing.T) {
	masked, hasPass := maskRedisURL("redis://default:supersecret@127.0.0.1:6379/0")
	if !hasPass || strings.Contains(masked, "supersecret") || !strings.Contains(masked, "REDACTED") {
		t.Fatalf("expected masked redis URL, got %q (hasPass=%v)", masked, hasPass)
	}

	if err := validateDBConnRequest(dbConnRequest{Host: "localhost\nJWT_SECRET=bad", Database: "db"}); err == nil {
		t.Fatalf("expected newline in host to fail validation")
	}
	if err := validateDBConnRequest(dbConnRequest{Host: "localhost", Port: "5432", User: "pg", Database: "app"}); err != nil {
		t.Fatalf("expected valid dbConnRequest, got %v", err)
	}
}

func TestFileUploadRequiresAuthAndThumbAllowlist(t *testing.T) {
	store := storage.NewSwitchableStorage(t.TempDir(), nil)
	authSvc := services.NewAuthService(nil, "test-secret-123456")
	ctrl := NewFileController(store, authSvc)

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/files", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	if err := ctrl.Upload(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated upload, got %d", rec.Code)
	}

	if _, _, _, ok := parseThumbSpec("123x456"); ok {
		t.Fatalf("expected arbitrary non-preset thumb dimension 123x456 to be rejected")
	}
	if w, h, _, ok := parseThumbSpec("100x100"); !ok || w != 100 || h != 100 {
		t.Fatalf("expected preset thumb 100x100 to be accepted")
	}
}

func TestConfigManagedSettingsReturn409Conflict(t *testing.T) {
	cfg := &config.Config{
		RedisManagedByConfig: true,
		RedisURL:             "redis://:secret@127.0.0.1:6379/0",
		DBManagedByConfig:    true,
		S3: config.S3EnvConfig{
			Managed:   true,
			Enabled:   true,
			Endpoint:  "https://s3.example.com",
			Bucket:    "bkt",
			AccessKey: "ak",
			SecretKey: "sk",
		},
		SMTP: config.SMTPEnvConfig{
			Managed: true,
			Enabled: true,
			Host:    "smtp.example.com",
			Port:    587,
		},
	}

	e := echo.New()
	stCtrl := NewSettingsController(nil, nil, nil)
	stCtrl.SetConfig(cfg)

	req := httptest.NewRequest(http.MethodPut, "/api/settings/s3", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if err := stCtrl.UpdateS3(e.NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 CONFIG_MANAGED for UpdateS3, got %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodPut, "/api/settings/redis", strings.NewReader(`{"redis_url":""}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	if err := stCtrl.UpdateRedis(e.NewContext(req2, rec2)); err != nil {
		t.Fatal(err)
	}
	if rec2.Code != http.StatusConflict {
		t.Fatalf("expected 409 CONFIG_MANAGED for UpdateRedis, got %d", rec2.Code)
	}

	opsCtrl := NewOpsController(nil, t.TempDir())
	opsCtrl.SetConfig(cfg)
	req3 := httptest.NewRequest(http.MethodPut, "/api/settings/mail", strings.NewReader(`{}`))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	if err := opsCtrl.UpdateMail(e.NewContext(req3, rec3)); err != nil {
		t.Fatal(err)
	}
	if rec3.Code != http.StatusConflict {
		t.Fatalf("expected 409 CONFIG_MANAGED for UpdateMail, got %d", rec3.Code)
	}

	req4 := httptest.NewRequest(http.MethodPut, "/api/settings/database", strings.NewReader(`{"host":"db","database":"mb"}`))
	req4.Header.Set("Content-Type", "application/json")
	rec4 := httptest.NewRecorder()
	c4 := e.NewContext(req4, rec4)
	c4.Set("auth_claims", &services.AuthClaims{UserID: "1", Role: "superuser"})
	if err := opsCtrl.UpdateDatabase(c4); err != nil {
		t.Fatal(err)
	}
	if rec4.Code != http.StatusConflict {
		t.Fatalf("expected 409 CONFIG_MANAGED for UpdateDatabase, got %d", rec4.Code)
	}
}
