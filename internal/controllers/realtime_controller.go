package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/realtime"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
)

var validChannelRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,64}$`)

// RealtimeController streams Server-Sent Events (SSE) to connected clients.
type RealtimeController struct {
	hub         *realtime.Hub
	records     *services.RecordService
	collections *services.CollectionService
	auth        *services.AuthService
}

// NewRealtimeController constructs a RealtimeController.
func NewRealtimeController(hub *realtime.Hub, records *services.RecordService, collections *services.CollectionService, auth ...*services.AuthService) *RealtimeController {
	var authSvc *services.AuthService
	if len(auth) > 0 {
		authSvc = auth[0]
	}
	return &RealtimeController{hub: hub, records: records, collections: collections, auth: authSvc}
}

// Stream handles GET /api/realtime.
// When ?collection= is provided, uses legacy Microbase SSE mode (event: connected).
// When omitted, uses PocketBase SSE protocol (event: PB_CONNECT + POST /api/realtime subscriptions).
func (h *RealtimeController) Stream(c echo.Context) error {
	w := c.Response()
	flusher, ok := w.Writer.(http.Flusher)
	if !ok {
		return echo.NewHTTPError(http.StatusInternalServerError, "streaming unsupported")
	}

	collection := strings.TrimSpace(c.QueryParam("collection"))
	if collection == "" {
		return h.streamPocketBase(c, flusher)
	}
	events, unsubscribe, err := h.hub.SubscribeWithIP(collection, services.RealClientIP(c))
	if err != nil {
		return echo.NewHTTPError(http.StatusTooManyRequests, err.Error())
	}
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	// Send initial connection event.
	fmt.Fprintf(w, "event: connected\ndata: {\"collection\":%q}\n\n", collection)
	flusher.Flush()

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	ctx := c.Request().Context()
	validSession := func() bool {
		claims := middlewares.GetAuthClaims(c)
		if claims == nil {
			return true
		}
		if claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) {
			return false
		}
		if claims.Role == "superuser" && !services.IsSuperuserIPAllowed(services.RealClientIP(c)) {
			return false
		}
		return h.auth != nil && h.auth.VerifySession(ctx, claims) == nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeat.C:
			if !validSession() {
				return nil
			}
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case evt, open := <-events:
			if !validSession() {
				return nil
			}
			if !open {
				return nil
			}
			col, err := h.collections.GetByName(ctx, evt.Collection)
			if err != nil {
				continue
			}
			claims := middlewares.GetAuthClaims(c)
			if claims != nil {
				if claims.ExpiresAt != nil && time.Now().After(claims.ExpiresAt.Time) {
					return nil
				}
				if h.auth != nil && h.auth.VerifySession(ctx, claims) != nil {
					return nil
				}
			}
			var rec models.Record
			switch v := evt.Record.(type) {
			case models.Record:
				rec = v
			case map[string]any:
				rec = models.Record(v)
			}
			if rec == nil || rec["id"] == nil {
				continue
			}
			if evt.Action == "delete" {
				if !h.records.CanViewSnapshot(ctx, col, claims, evt.Snapshot) {
					continue
				}
			} else {
				rec, err = h.records.GetByID(ctx, evt.Collection, fmt.Sprint(rec["id"]), claims)
				if err != nil {
					continue
				}
			}
			evt.Record = services.VisibleRecord(col, claims, rec)
			payload, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evt.Action, payload)
			flusher.Flush()
		}
	}
}

func (h *RealtimeController) streamPocketBase(c echo.Context, flusher http.Flusher) error {
	w := c.Response()
	clientIP := services.RealClientIP(c)
	sess, cleanup, err := h.hub.RegisterClient(clientIP)
	if err != nil {
		return echo.NewHTTPError(http.StatusTooManyRequests, err.Error())
	}
	defer cleanup()
	sess.SetInitialClaims(middlewares.GetAuthClaims(c))

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	fmt.Fprintf(w, "id:%s\nevent:PB_CONNECT\ndata:{\"clientId\":%q}\n\n", sess.ID, sess.ID)
	flusher.Flush()

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	ctx := c.Request().Context()
	validClaims := func(raw any) (*services.AuthClaims, bool) {
		claims, _ := raw.(*services.AuthClaims)
		if claims == nil {
			return nil, true
		}
		if claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) {
			return nil, false
		}
		if claims.Role == "superuser" && !services.IsSuperuserIPAllowed(clientIP) {
			return nil, false
		}
		if h.auth == nil || h.auth.VerifySession(ctx, claims) != nil {
			return nil, false
		}
		return claims, true
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeat.C:
			_, rawClaims := sess.Snapshot()
			if _, ok := validClaims(rawClaims); !ok {
				return nil
			}
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case bmsg, open := <-sess.Broadcasts:
			if !open {
				return nil
			}
			topics, rawClaims := sess.Snapshot()
			if _, ok := validClaims(rawClaims); !ok {
				return nil
			}
			matched := realtime.MatchingBroadcastTopics(topics, bmsg.Channel)
			if len(matched) == 0 {
				continue
			}
			payload, err := json.Marshal(bmsg)
			if err != nil {
				continue
			}
			for _, topic := range matched {
				fmt.Fprintf(w, "event:%s\ndata:%s\n\n", topic, payload)
			}
			flusher.Flush()
		case evt, open := <-sess.Events:
			if !open {
				return nil
			}
			topics, rawClaims := sess.Snapshot()
			claims, ok := validClaims(rawClaims)
			if !ok {
				return nil
			}
			var rec models.Record
			switch v := evt.Record.(type) {
			case models.Record:
				rec = v
			case map[string]any:
				rec = models.Record(v)
			}
			if rec == nil || rec["id"] == nil {
				continue
			}
			recID := fmt.Sprint(rec["id"])
			matched := realtime.MatchingTopics(topics, evt.Collection, recID)
			if len(matched) == 0 {
				continue
			}
			col, err := h.collections.GetByName(ctx, evt.Collection)
			if err != nil {
				continue
			}
			if evt.Action == "delete" {
				if !h.records.CanViewSnapshot(ctx, col, claims, evt.Snapshot) {
					continue
				}
			} else {
				rec, err = h.records.GetByID(ctx, evt.Collection, recID, claims)
				if err != nil {
					continue
				}
			}
			visible := services.VisibleRecord(col, claims, rec)
			payload, err := json.Marshal(map[string]any{
				"action": evt.Action,
				"record": visible,
			})
			if err != nil {
				continue
			}
			for _, topic := range matched {
				fmt.Fprintf(w, "event:%s\ndata:%s\n\n", topic, payload)
			}
			flusher.Flush()
		}
	}
}

// Subscribe handles PocketBase-compatible POST /api/realtime with { clientId, subscriptions }.
func (h *RealtimeController) Subscribe(c echo.Context) error {
	var req struct {
		ClientID      string   `json:"clientId"`
		Subscriptions []string `json:"subscriptions"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid subscription payload")
	}
	if strings.TrimSpace(req.ClientID) == "" {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", "clientId is required")
	}
	err := h.hub.SetSubscriptions(req.ClientID, services.RealClientIP(c), req.Subscriptions, middlewares.GetAuthClaims(c))
	switch {
	case errors.Is(err, realtime.ErrClientNotFound):
		return response.Error(c, http.StatusNotFound, "CLIENT_NOT_FOUND", "realtime client not found")
	case errors.Is(err, realtime.ErrClientIPMismatch):
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", "client ownership mismatch")
	case errors.Is(err, realtime.ErrTooManySubscriptions):
		return response.Error(c, http.StatusBadRequest, "TOO_MANY_SUBSCRIPTIONS", err.Error())
	case err != nil:
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return c.NoContent(http.StatusNoContent)
}

// Broadcast handles POST /api/realtime/broadcast for Supabase-style ephemeral channel messages.
func (h *RealtimeController) Broadcast(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required for broadcast")
	}
	var req struct {
		Channel string         `json:"channel"`
		Event   string         `json:"event"`
		Payload map[string]any `json:"payload"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid broadcast payload")
	}
	if !validChannelRe.MatchString(req.Channel) || !validChannelRe.MatchString(req.Event) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", "invalid channel or event name")
	}
	if raw, err := json.Marshal(req.Payload); err != nil || len(raw) > 64*1024 {
		return response.Error(c, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "broadcast payload exceeds 64KB")
	}
	sender := claims.RecordID
	if sender == "" {
		sender = claims.UserID
	}
	h.hub.PublishBroadcast(realtime.BroadcastMessage{
		Channel:  req.Channel,
		Event:    req.Event,
		Payload:  req.Payload,
		SenderID: sender,
	})
	return response.OK(c, map[string]any{"sent": true})
}

// PresenceList handles GET /api/realtime/presence/:channel.
func (h *RealtimeController) PresenceList(c echo.Context) error {
	if middlewares.GetAuthClaims(c) == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
	}
	ch := c.Param("channel")
	if !validChannelRe.MatchString(ch) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", "invalid channel name")
	}
	return response.OK(c, map[string]any{"channel": ch, "presence": h.hub.ListPresence(ch)})
}

// PresenceTrack handles POST /api/realtime/presence/:channel ({ action: "track" | "untrack", state: {...} }).
func (h *RealtimeController) PresenceTrack(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
	}
	ch := c.Param("channel")
	if !validChannelRe.MatchString(ch) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", "invalid channel name")
	}
	var req struct {
		Action string         `json:"action"`
		State  map[string]any `json:"state"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid presence payload")
	}
	key := claims.RecordID
	if key == "" {
		key = claims.UserID
	}
	if strings.EqualFold(req.Action, "untrack") {
		h.hub.UntrackPresence(ch, key)
	} else {
		if raw, err := json.Marshal(req.State); err != nil || len(raw) > 8*1024 {
			return response.Error(c, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "presence state exceeds 8KB")
		}
		h.hub.TrackPresence(ch, key, req.State)
	}
	return response.OK(c, map[string]any{"channel": ch, "key": key, "presence": h.hub.ListPresence(ch)})
}
