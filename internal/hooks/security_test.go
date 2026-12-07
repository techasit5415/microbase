package hooks

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestHooksAuthZCollectionIsolationAndSuperuser(t *testing.T) {
	eng := NewEngine(nil)
	err := eng.LoadScript("authz.pb.js", `
		routerAdd("GET", "/api/hook/staff-only", (e) => {
			return e.json(200, { id: e.auth.get("id"), email: e.auth.get("email") });
		}, $apis.requireAuth("staff"));

		routerAdd("POST", "/api/hook/super-only", (e) => {
			return e.json(200, { super: e.auth.getBool("is_superuser"), id: e.auth.get("id") });
		}, $apis.requireSuperuserAuth());
	`)
	if err != nil {
		t.Fatalf("LoadScript failed: %v", err)
	}

	ec := echo.New()
	eng.RegisterRoutes(ec, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			switch c.Request().Header.Get("X-Role") {
			case "customer":
				c.Set("auth_claims", map[string]any{"record_id": "cust_1", "collection": "customers", "email": "c@test.local", "role": "user"})
			case "staff":
				c.Set("auth_claims", map[string]any{"record_id": "stf_9", "collection": "staff", "email": "s@test.local", "role": "user"})
			case "superuser":
				c.Set("auth_claims", map[string]any{"user_id": "sup_1", "email": "root@test.local", "role": "superuser"})
			}
			return next(c)
		}
	})

	// 1. Token from "customers" collection must be rejected on $apis.requireAuth("staff") (MB-02)
	req := httptest.NewRequest(http.MethodGet, "/api/hook/staff-only", nil)
	req.Header.Set("X-Role", "customer")
	rec := httptest.NewRecorder()
	ec.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong auth collection, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Token from "staff" collection succeeds and populates e.auth.get("id") from record_id
	req = httptest.NewRequest(http.MethodGet, "/api/hook/staff-only", nil)
	req.Header.Set("X-Role", "staff")
	rec = httptest.NewRecorder()
	ec.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"stf_9"`) {
		t.Fatalf("expected 200 with id=stf_9, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Non-superuser rejected on $apis.requireSuperuserAuth()
	req = httptest.NewRequest(http.MethodPost, "/api/hook/super-only", nil)
	req.Header.Set("X-Role", "staff")
	rec = httptest.NewRecorder()
	ec.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on super-only route for staff user, got %d", rec.Code)
	}

	// 4. Real superuser (Role == "superuser") succeeds on $apis.requireSuperuserAuth()
	req = httptest.NewRequest(http.MethodPost, "/api/hook/super-only", nil)
	req.Header.Set("X-Role", "superuser")
	rec = httptest.NewRecorder()
	ec.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"super":true`) {
		t.Fatalf("expected 200 for superuser, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHooksFilterSanitizerAndSSRFBlock(t *testing.T) {
	// SQL stacked query / comment / UNION / system table probing rejected (MB-06)
	badFilters := []string{
		"id = '1'; DROP TABLE users",
		"id = '1' -- comment",
		"id = '1' UNION SELECT password_hash FROM _superusers",
	}
	for _, bf := range badFilters {
		if _, _, err := sanitizePBHookFilter(bf, nil); err == nil {
			t.Fatalf("expected malicious hook filter %q to be rejected", bf)
		}
	}

	// Valid parameterized PB filter translates && / || and {:param} cleanly
	where, args, err := sanitizePBHookFilter("status = {:st} && active = true", map[string]any{"st": "open"})
	if err != nil {
		t.Fatalf("expected valid hook filter accepted, got %v", err)
	}
	if !strings.Contains(where, "$1") || !strings.Contains(where, " AND ") || len(args) != 1 || args[0] != "open" {
		t.Fatalf("unexpected sanitized where=%q args=%v", where, args)
	}

	// $http.send blocks SSRF to loopback / internal IP
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	eng := NewEngine(nil)
	t.Setenv("ALLOW_PRIVATE_WEBHOOKS", "false")
	err = eng.LoadScript("ssrf.js", `
		$http.send({ url: "`+srv.URL+`" });
	`)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected $http.send to block loopback SSRF, got %v", err)
	}
}
