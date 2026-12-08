package middlewares

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
)

const (
	contextUserKey         = "auth_claims"
	AdminSessionCookieName = "mb_admin_token"
)

func isSafeHTTPMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

func extractToken(c echo.Context) (string, bool) {
	header := c.Request().Header.Get("Authorization")
	if strings.HasPrefix(header, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")), false
	}
	// Only allow ?token= query parameter on SSE realtime stream (EventSource cannot set custom headers).
	if c.Request().URL.Path == "/api/realtime" {
		if q := strings.TrimSpace(c.QueryParam("token")); q != "" {
			return q, false
		}
	}
	if cookie, err := c.Cookie(AdminSessionCookieName); err == nil {
		if val := strings.TrimSpace(cookie.Value); val != "" {
			return val, true
		}
	}
	return "", false
}

func csrfCheckFailed(c echo.Context, fromCookie bool) bool {
	if !fromCookie || isSafeHTTPMethod(c.Request().Method) {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(c.Request().Header.Get("X-Requested-With")), "Microbase")
}

// RequireAuth validates the Bearer JWT token (or HttpOnly admin cookie) and attaches AuthClaims to the request context.
func RequireAuth(authSvc *services.AuthService) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			tokenStr, fromCookie := extractToken(c)
			if tokenStr == "" {
				return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "missing bearer token")
			}
			if csrfCheckFailed(c, fromCookie) {
				return response.Error(c, http.StatusForbidden, "CSRF_FAILED", "missing required X-Requested-With header for cookie-authenticated request")
			}

			claims, err := authSvc.ParseToken(tokenStr)
			if err != nil {
				return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "invalid or expired token")
			}
			if err := authSvc.VerifySession(c.Request().Context(), claims); err != nil {
				return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "session revoked or account no longer exists")
			}
			if claims.Role == "superuser" && !services.IsSuperuserIPAllowed(services.RealClientIP(c)) {
				return response.Error(c, http.StatusForbidden, "IP_NOT_ALLOWED", "superuser access is restricted to allowed IP addresses")
			}

			c.Set(contextUserKey, claims)
			return next(c)
		}
	}
}

// RequireSuperuser validates the Bearer JWT token (or HttpOnly admin cookie) and enforces that the caller has Role == "superuser".
func RequireSuperuser(authSvc *services.AuthService) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			tokenStr, fromCookie := extractToken(c)
			if tokenStr == "" {
				return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "superuser authentication required")
			}
			if csrfCheckFailed(c, fromCookie) {
				return response.Error(c, http.StatusForbidden, "CSRF_FAILED", "missing required X-Requested-With header for cookie-authenticated request")
			}

			claims, err := authSvc.ParseToken(tokenStr)
			if err != nil {
				return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "invalid or expired token")
			}
			if claims.Role != "superuser" {
				return response.Error(c, http.StatusForbidden, "FORBIDDEN", "only superusers can access this endpoint")
			}
			if err := authSvc.VerifySession(c.Request().Context(), claims); err != nil {
				return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "superuser session revoked or account deleted")
			}
			if !services.IsSuperuserIPAllowed(services.RealClientIP(c)) {
				return response.Error(c, http.StatusForbidden, "IP_NOT_ALLOWED", "superuser access is restricted to allowed IP addresses")
			}

			c.Set(contextUserKey, claims)
			return next(c)
		}
	}
}

// GetAuthClaims retrieves the authenticated user's claims from the Echo context.
func GetAuthClaims(c echo.Context) *services.AuthClaims {
	claims, _ := c.Get(contextUserKey).(*services.AuthClaims)
	return claims
}

// OptionalAuth parses a Bearer JWT (or HttpOnly admin cookie) if present and attaches AuthClaims, allowing anonymous access otherwise.
func OptionalAuth(authSvc *services.AuthService) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if tokenStr, fromCookie := extractToken(c); tokenStr != "" && !csrfCheckFailed(c, fromCookie) {
				if claims, err := authSvc.ParseToken(tokenStr); err == nil {
					if authSvc.VerifySession(c.Request().Context(), claims) == nil {
						if claims.Role != "superuser" || services.IsSuperuserIPAllowed(services.RealClientIP(c)) {
							c.Set(contextUserKey, claims)
						}
					}
				}
			}
			return next(c)
		}
	}
}
