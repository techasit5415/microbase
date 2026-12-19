package controllers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
)

type SuperuserController struct {
	service *services.SuperuserService
}

func NewSuperuserController(svc *services.SuperuserService) *SuperuserController {
	return &SuperuserController{service: svc}
}

func (h *SuperuserController) Status(c echo.Context) error {
	has, err := h.service.HasSuperuser(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"has_superuser": has})
}

// Me handles GET /api/superusers/me (Superuser only) to verify the active Admin UI session.
func (h *SuperuserController) Me(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || claims.Role != "superuser" {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "superuser authentication required")
	}
	return response.OK(c, map[string]any{
		"id":    claims.UserID,
		"email": claims.Email,
		"role":  claims.Role,
	})
}

func isHTTPSRequest(c echo.Context) bool {
	if c.IsTLS() {
		return true
	}
	return services.GetCachedAppSettings().TrustedProxy.Enabled &&
		c.Request().Header.Get("X-Forwarded-Proto") == "https"
}

func setAdminSessionCookie(c echo.Context, token string) {
	c.SetCookie(&http.Cookie{
		Name:     middlewares.AdminSessionCookieName,
		Value:    token,
		Path:     "/api",
		HttpOnly: true,
		Secure:   isHTTPSRequest(c),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   86400, // 1 day (24h), matching superuser JWT TTL
		Expires:  time.Now().Add(24 * time.Hour),
	})
}

func (h *SuperuserController) Logout(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || claims.Role != "superuser" {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "superuser authentication required")
	}
	if err := h.service.RevokeSessions(c.Request().Context(), claims.UserID); err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to revoke sessions")
	}
	c.SetCookie(&http.Cookie{
		Name:     middlewares.AdminSessionCookieName,
		Value:    "",
		Path:     "/api",
		HttpOnly: true,
		Secure:   isHTTPSRequest(c),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	return response.OK(c, map[string]any{"logged_out": true})
}

func (h *SuperuserController) Setup(c echo.Context) error {
	var req services.SuperuserSetupRequest
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	res, err := h.service.Setup(c.Request().Context(), req)
	if errors.Is(err, services.ErrSetupLocked) {
		return response.Error(c, http.StatusForbidden, "SETUP_LOCKED", err.Error())
	}
	if errors.Is(err, services.ErrInvalidSetupOTP) {
		return response.Error(c, http.StatusUnauthorized, "INVALID_SETUP_OTP", err.Error())
	}
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if errors.Is(err, services.ErrEmailExists) {
		return response.Error(c, http.StatusConflict, "EMAIL_EXISTS", "superuser already exists")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	setAdminSessionCookie(c, res.Token)
	return response.Created(c, res)
}

func (h *SuperuserController) Create(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || claims.Role != "superuser" {
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", "only superusers can create superuser accounts")
	}
	var req models.RegisterRequest
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	u, err := h.service.Create(c.Request().Context(), req)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if errors.Is(err, services.ErrEmailExists) {
		return response.Error(c, http.StatusConflict, "EMAIL_EXISTS", "superuser email already exists")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.Created(c, u)
}

func (h *SuperuserController) Delete(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || claims.Role != "superuser" {
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", "only superusers can delete superuser accounts")
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid superuser id")
	}
	err := h.service.Delete(c.Request().Context(), id)
	if errors.Is(err, services.ErrLastSuperuser) {
		return response.Error(c, http.StatusBadRequest, "LAST_SUPERUSER", err.Error())
	}
	if errors.Is(err, services.ErrRecordNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "superuser not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"deleted": id})
}

func (h *SuperuserController) Login(c echo.Context) error {
	var req models.LoginRequest
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	res, err := h.service.Login(c.Request().Context(), req)
	if errors.Is(err, services.ErrInvalidCredentials) {
		return response.Error(c, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid superuser credentials")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	services.RecordAuthOrigin("_superusers", res.User.ID, c.RealIP(), c.Request().UserAgent())
	setAdminSessionCookie(c, res.Token)
	return response.OK(c, res)
}

func (h *SuperuserController) Refresh(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || claims.Role != "superuser" {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "superuser authentication required")
	}
	res, err := h.service.Refresh(c.Request().Context(), claims.UserID)
	if err != nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "superuser session invalid")
	}
	setAdminSessionCookie(c, res.Token)
	return response.OK(c, res)
}

func (h *SuperuserController) Update(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || claims.Role != "superuser" {
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", "only superusers can update superuser accounts")
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid superuser id")
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	u, err := h.service.Update(c.Request().Context(), id, req.Email, req.Password)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if errors.Is(err, services.ErrEmailExists) {
		return response.Error(c, http.StatusConflict, "EMAIL_EXISTS", "superuser email already exists")
	}
	if errors.Is(err, services.ErrRecordNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "superuser not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, u)
}
