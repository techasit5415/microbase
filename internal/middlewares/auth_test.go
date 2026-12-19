package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/services"
)

func TestRequireSuperuserGuard(t *testing.T) {
	authSvc := services.NewAuthService(nil, "test-secret-key-12345")
	userTok, _ := authSvc.GenerateCollectionToken("users", "10", "user@test.com", "user")
	superTok, _ := authSvc.GenerateToken(models.User{ID: "1", Email: "admin@test.com", Role: "superuser"})

	e := echo.New()
	e.GET("/admin", func(c echo.Context) error {
		return c.String(http.StatusOK, "ok")
	}, RequireSuperuser(authSvc))

	// 1. Anonymous -> 401
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for anonymous, got %d", rec.Code)
	}

	// 2. Regular user -> 403
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+userTok)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for regular user, got %d", rec.Code)
	}

	// 3. Superuser via Bearer header -> 200
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+superTok)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for superuser, got %d", rec.Code)
	}

	// 4. Superuser via ?token= query param on non-SSE routes -> 401 (blocked to prevent token leakage in logs/history)
	req = httptest.NewRequest(http.MethodGet, "/admin?token="+superTok, nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for query token on /admin, got %d", rec.Code)
	}

	// 5. Query param ?token= is allowed only on /api/realtime SSE endpoint -> 200
	e.GET("/api/realtime", func(c echo.Context) error {
		return c.String(http.StatusOK, "ok")
	}, RequireAuth(authSvc))
	req = httptest.NewRequest(http.MethodGet, "/api/realtime?token="+userTok, nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for query token on /api/realtime, got %d", rec.Code)
	}
}

func TestFileTokenCannotAuthenticateAdmin(t *testing.T) {
	authSvc := services.NewAuthService(nil, "test-secret-key-12345")
	accessToken, err := authSvc.GenerateToken(models.User{ID: "1", Role: "superuser"})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := authSvc.ParseToken(accessToken)
	if err != nil {
		t.Fatal(err)
	}
	token, err := authSvc.GenerateFileToken(claims)
	if err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	e.GET("/admin", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) }, RequireSuperuser(authSvc))
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("file token accepted: %d", rec.Code)
	}
}

func TestAdminCookieAuthAndCSRFGuard(t *testing.T) {
	authSvc := services.NewAuthService(nil, "test-secret-key-12345")
	superTok, _ := authSvc.GenerateToken(models.User{ID: "1", Email: "admin@test.com", Role: "superuser"})

	e := echo.New()
	e.GET("/admin", func(c echo.Context) error { return c.NoContent(http.StatusOK) }, RequireSuperuser(authSvc))
	e.POST("/admin", func(c echo.Context) error { return c.NoContent(http.StatusOK) }, RequireSuperuser(authSvc))

	// 1. Safe GET with HttpOnly cookie -> 200
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.AddCookie(&http.Cookie{Name: AdminSessionCookieName, Value: superTok})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for GET with admin cookie, got %d", rec.Code)
	}

	// 2. Mutating POST with cookie WITHOUT X-Requested-With -> 403 CSRF_FAILED
	req = httptest.NewRequest(http.MethodPost, "/admin", nil)
	req.AddCookie(&http.Cookie{Name: AdminSessionCookieName, Value: superTok})
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF failure for POST with cookie without X-Requested-With, got %d", rec.Code)
	}

	// 3. Mutating POST with cookie WITH X-Requested-With: Microbase -> 200
	req = httptest.NewRequest(http.MethodPost, "/admin", nil)
	req.AddCookie(&http.Cookie{Name: AdminSessionCookieName, Value: superTok})
	req.Header.Set("X-Requested-With", "Microbase")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for POST with admin cookie + CSRF header, got %d", rec.Code)
	}
}
