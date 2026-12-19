package controllers

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
)

// OAuthController handles OAuth2/OIDC provider configuration and login flows.
type OAuthController struct {
	service     *services.OAuthService
	collections *services.CollectionService
	records     *services.RecordService
}

// NewOAuthController constructs an OAuthController.
func NewOAuthController(svc *services.OAuthService) *OAuthController {
	return &OAuthController{service: svc}
}

// SetCollectionServices attaches CollectionService and RecordService for PocketBase-compatible collection OAuth endpoints.
func (h *OAuthController) SetCollectionServices(colSvc *services.CollectionService, recSvc *services.RecordService) {
	h.collections = colSvc
	h.records = recSvc
}

// AuthMethods handles GET /api/auth/methods.
func (h *OAuthController) AuthMethods(c echo.Context) error {
	methods, err := h.service.AuthMethods(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, methods)
}

// ListProviders handles GET /api/oauth/providers.
func (h *OAuthController) ListProviders(c echo.Context) error {
	providers, err := h.service.ListProviders(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"items": providers})
}

// UpdateProvider handles PUT /api/oauth/providers/:name.
func (h *OAuthController) UpdateProvider(c echo.Context) error {
	var req services.UpdateProviderRequest
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}

	updated, err := h.service.UpdateProvider(c.Request().Context(), c.Param("name"), req)
	if errors.Is(err, services.ErrProviderNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "oauth provider not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, updated)
}

// Start handles GET /api/auth/oauth/:provider?redirect_to=<optional>.
func (h *OAuthController) Start(c echo.Context) error {
	provider := c.Param("provider")
	callbackURL := buildCallbackURL(c, provider)
	if callbackURL == "" {
		return response.Error(c, http.StatusBadRequest, "OAUTH_CALLBACK_NOT_CONFIGURED", "set app_url before enabling OAuth")
	}
	redirectTo := c.QueryParam("redirect_to")

	authURL, err := h.service.StartAuth(c.Request().Context(), provider, callbackURL, redirectTo)
	if errors.Is(err, services.ErrProviderNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "oauth provider not found")
	}
	if errors.Is(err, services.ErrInvalidInput) || errors.Is(err, services.ErrAuthCollectionNotConfigured) {
		return response.Error(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return c.Redirect(http.StatusTemporaryRedirect, authURL)
}

// Callback handles GET /api/auth/oauth/:provider/callback.
func (h *OAuthController) Callback(c echo.Context) error {
	provider := c.Param("provider")
	code := c.QueryParam("code")
	state := c.QueryParam("state")
	callbackURL := buildCallbackURL(c, provider)

	result, err := h.service.HandleCallback(c.Request().Context(), provider, code, state, callbackURL)
	if errors.Is(err, services.ErrInvalidState) {
		return response.Error(c, http.StatusBadRequest, "INVALID_STATE", "invalid or expired oauth state")
	}
	if errors.Is(err, services.ErrProviderNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "oauth provider not found")
	}
	if err != nil {
		return response.Error(c, http.StatusBadGateway, "OAUTH_FAILED", err.Error())
	}

	if result.RedirectURL != "" {
		return c.Redirect(http.StatusTemporaryRedirect, result.RedirectURL)
	}
	return response.OK(c, result.Auth)
}

// Exchange handles POST /api/auth/oauth/exchange with {"code": "..."}.
func (h *OAuthController) Exchange(c echo.Context) error {
	var req struct {
		Code string `json:"code"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}

	authRes, err := h.service.ExchangeCode(c.Request().Context(), req.Code)
	if errors.Is(err, services.ErrInvalidCode) {
		return response.Error(c, http.StatusBadRequest, "INVALID_CODE", "invalid or expired exchange code")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, authRes)
}

// CollectionAuthMethods handles PocketBase-compatible GET /api/collections/:name/auth-methods.
func (h *OAuthController) CollectionAuthMethods(c echo.Context) error {
	if h.collections == nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", "collection service not configured")
	}
	col, err := h.collections.GetByName(c.Request().Context(), c.Param("name"))
	if err != nil {
		return response.Error(c, http.StatusNotFound, "COLLECTION_NOT_FOUND", "collection not found")
	}
	res, err := h.service.CollectionAuthMethods(c.Request().Context(), col)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, res)
}

// AuthWithOAuth2 handles PocketBase-compatible POST /api/collections/:name/auth-with-oauth2.
func (h *OAuthController) AuthWithOAuth2(c echo.Context) error {
	if h.collections == nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", "collection service not configured")
	}
	col, err := h.collections.GetByName(c.Request().Context(), c.Param("name"))
	if err != nil {
		return response.Error(c, http.StatusNotFound, "COLLECTION_NOT_FOUND", "collection not found")
	}
	var req services.PBAuthWithOAuth2Request
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	res, err := h.service.AuthWithOAuth2Code(c.Request().Context(), col, req)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
	}
	if errors.Is(err, services.ErrProviderNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "oauth provider not found")
	}
	if errors.Is(err, services.ErrForbidden) {
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", err.Error())
	}
	if err != nil {
		return response.Error(c, http.StatusBadGateway, "OAUTH_FAILED", err.Error())
	}
	if exp := c.QueryParam("expand"); exp != "" && h.records != nil && res.Record != nil {
		recID := fmt.Sprint(res.Record["id"])
		claims := &services.AuthClaims{Collection: col.Name, RecordID: recID, Email: res.Meta.Email, Role: "user"}
		h.records.ExpandRecords(c.Request().Context(), col, []models.Record{res.Record}, exp, claims)
	}
	if fields := c.QueryParam("fields"); fields != "" && res.Record != nil {
		res.Record = projectFields(res.Record, fields)
	}
	return response.OK(c, res)
}

func buildCallbackURL(c echo.Context, provider string) string {
	if appURL := strings.TrimRight(strings.TrimSpace(services.GetCachedAppSettings().AppURL), "/"); appURL != "" {
		if u, err := url.Parse(appURL); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return fmt.Sprintf("%s/api/auth/oauth/%s/callback", appURL, provider)
		}
	}
	return ""
}
