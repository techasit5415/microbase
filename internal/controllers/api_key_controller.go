package controllers

import (
	"net/http"

	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"

	"github.com/labstack/echo/v4"
)

type APIKeyController struct {
	svc *services.APIKeyService
}

func NewAPIKeyController(svc *services.APIKeyService) *APIKeyController {
	return &APIKeyController{svc: svc}
}

func (ctrl *APIKeyController) List(c echo.Context) error {
	keys, err := ctrl.svc.List(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, keys)
}

func (ctrl *APIKeyController) Create(c echo.Context) error {
	var req services.CreateAPIKeyRequest
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	key, rawSecret, err := ctrl.svc.Create(c.Request().Context(), req)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
	}
	return response.Created(c, map[string]any{
		"key":    key,
		"secret": rawSecret,
	})
}

func (ctrl *APIKeyController) Update(c echo.Context) error {
	id := c.Param("id")
	var req services.UpdateAPIKeyRequest
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	key, err := ctrl.svc.Update(c.Request().Context(), id, req)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "UPDATE_ERROR", err.Error())
	}
	return response.OK(c, key)
}

func (ctrl *APIKeyController) Delete(c echo.Context) error {
	id := c.Param("id")
	if err := ctrl.svc.Delete(c.Request().Context(), id); err != nil {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", err.Error())
	}
	return response.OK(c, map[string]any{"deleted": true})
}
