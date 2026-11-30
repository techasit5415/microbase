package controllers

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/services"
)

func isCollectionExposedInOpenAPI(col models.Collection, claims *services.AuthClaims) bool {
	if claims != nil && claims.Role == "superuser" {
		return true
	}
	if len(col.APIRules) == 0 {
		return false
	}
	for _, action := range []string{"list", "view", "create", "update", "delete"} {
		rule, ok := col.APIRules[action]
		if !ok {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(rule))
		if lower != "locked" && lower != "superuser" {
			return true
		}
	}
	return false
}

// OpenAPIController dynamically generates an OpenAPI 3.0 spec from registered collections.
type OpenAPIController struct {
	collections *services.CollectionService
}

func NewOpenAPIController(colSvc *services.CollectionService) *OpenAPIController {
	return &OpenAPIController{collections: colSvc}
}

// Spec handles GET /api/openapi.json.
func (h *OpenAPIController) Spec(c echo.Context) error {
	cols, err := h.collections.List(c.Request().Context())
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	paths := map[string]any{
		"/api/files": map[string]any{"post": map[string]any{"summary": "Upload file", "tags": []string{"Storage"}}},
	}

	claims := middlewares.GetAuthClaims(c)
	for _, col := range cols {
		if !isCollectionExposedInOpenAPI(col, claims) {
			continue
		}
		listPath := fmt.Sprintf("/api/collections/%s/records", col.Name)
		itemPath := fmt.Sprintf("/api/collections/%s/records/{id}", col.Name)
		paths[listPath] = map[string]any{
			"get":  map[string]any{"summary": "List " + col.Name, "tags": []string{col.Name}},
			"post": map[string]any{"summary": "Create " + col.Name, "tags": []string{col.Name}},
		}
		paths[itemPath] = map[string]any{
			"get":    map[string]any{"summary": "Get " + col.Name + " by ID", "tags": []string{col.Name}},
			"patch":  map[string]any{"summary": "Update " + col.Name, "tags": []string{col.Name}},
			"delete": map[string]any{"summary": "Delete " + col.Name, "tags": []string{col.Name}},
		}
		if col.Type == "auth" {
			basePath := fmt.Sprintf("/api/collections/%s", col.Name)
			paths[basePath+"/register"] = map[string]any{"post": map[string]any{"summary": "Register " + col.Name, "tags": []string{col.Name}}}
			paths[basePath+"/auth-with-password"] = map[string]any{"post": map[string]any{"summary": "Authenticate " + col.Name, "tags": []string{col.Name}}}
			paths[basePath+"/auth-refresh"] = map[string]any{"post": map[string]any{"summary": "Refresh " + col.Name + " token", "tags": []string{col.Name}}}
		}
	}

	return c.JSON(http.StatusOK, map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":   "Microbase API",
			"version": config.Version,
		},
		"paths": paths,
	})
}
