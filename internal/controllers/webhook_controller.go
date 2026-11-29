package controllers

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
)

type WebhookController struct {
	service *services.WebhookService
}

func NewWebhookController(svc *services.WebhookService) *WebhookController {
	return &WebhookController{service: svc}
}

func (h *WebhookController) List(c echo.Context) error {
	items, err := h.service.List(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"items": items})
}

func (h *WebhookController) Create(c echo.Context) error {
	var req services.CreateWebhookInput
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	w, err := h.service.Create(c.Request().Context(), req)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.Created(c, w)
}

func (h *WebhookController) Update(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid webhook id")
	}
	var req services.CreateWebhookInput
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	w, err := h.service.Update(c.Request().Context(), id, req)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if errors.Is(err, services.ErrRecordNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "webhook not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, w)
}

func (h *WebhookController) Toggle(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid webhook id")
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	if err := h.service.Toggle(c.Request().Context(), id, req.Enabled); err != nil {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "webhook not found")
	}
	return response.OK(c, map[string]any{"id": id, "enabled": req.Enabled})
}

func (h *WebhookController) Test(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid webhook id")
	}
	status, err := h.service.Test(c.Request().Context(), id)
	if errors.Is(err, services.ErrRecordNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "webhook not found")
	}
	if err != nil {
		return response.Error(c, http.StatusBadGateway, "WEBHOOK_TEST_FAILED", status)
	}
	return response.OK(c, map[string]any{"id": id, "status": status})
}

func (h *WebhookController) Delete(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid webhook id")
	}
	if err := h.service.Delete(c.Request().Context(), id); err != nil {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "webhook not found")
	}
	return response.OK(c, map[string]any{"deleted": id})
}

func (h *WebhookController) ListLogs(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid webhook id")
	}
	items, err := h.service.ListLogs(c.Request().Context(), id, 50)
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"items": items})
}

func (h *WebhookController) ReplayLog(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid webhook id")
	}
	logID, err := strconv.ParseInt(c.Param("logId"), 10, 64)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_ID", "invalid log id")
	}
	status, err := h.service.ReplayLog(c.Request().Context(), id, logID)
	if errors.Is(err, services.ErrRecordNotFound) {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "webhook or delivery log not found")
	}
	if err != nil {
		return response.Error(c, http.StatusBadGateway, "WEBHOOK_REPLAY_FAILED", status)
	}
	return response.OK(c, map[string]any{"id": id, "log_id": logID, "status": status})
}
