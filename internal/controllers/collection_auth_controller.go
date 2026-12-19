package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
)

// CollectionAuthController provides register, auth-with-password, and auth-refresh for ANY Type: Auth collection.
type CollectionAuthController struct {
	pool        *pgxpool.Pool
	collections *services.CollectionService
	auth        *services.AuthService
	records     *services.RecordService
}

func NewCollectionAuthController(pool *pgxpool.Pool, colSvc *services.CollectionService, authSvc *services.AuthService) *CollectionAuthController {
	return &CollectionAuthController{pool: pool, collections: colSvc, auth: authSvc}
}

// SetRecordService attaches RecordService so auth-with-password, register, and auth-refresh can validate file references and expand relations.
func (h *CollectionAuthController) SetRecordService(recSvc *services.RecordService) {
	h.records = recSvc
}

func authTableName(col *models.Collection) string {
	return col.Name
}

// Register handles POST /api/collections/:name/register for any Auth collection.
func (h *CollectionAuthController) Register(c echo.Context) error {
	col, err := h.collections.GetByName(c.Request().Context(), c.Param("name"))
	if err != nil {
		return response.Error(c, http.StatusNotFound, "COLLECTION_NOT_FOUND", "collection not found")
	}
	if col.Type != "auth" {
		return response.Error(c, http.StatusBadRequest, "NOT_AUTH_COLLECTION", "collection is not an auth collection")
	}

	var raw map[string]any
	if err := json.NewDecoder(c.Request().Body).Decode(&raw); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	claims := middlewares.GetAuthClaims(c)
	if err := services.EvalCreateRuleWithDB(c.Request().Context(), h.pool, col, claims, raw); err != nil {
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", "access denied by create api rule")
	}

	email := strings.ToLower(strings.TrimSpace(fmt.Sprint(raw["email"])))
	password, _ := raw["password"].(string)
	if !strings.Contains(email, "@") || len(password) < 8 {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", "valid email and password (min 8 chars) required")
	}

	hash, err := services.HashPassword(password)
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}

	tokenKey := services.GenerateFromPattern("[a-zA-Z0-9]{50}")
	cols := []string{"email", "password_hash", "token_key"}
	placeholders := []string{"$1", "$2", "$3"}
	args := []any{email, hash, tokenKey}
	idx := 4

	if col.IDType == "text" {
		pat := col.IDAutogeneratePattern
		if pat == "" {
			pat = "[a-z0-9]{15}"
		}
		idVal := services.GenerateFromPattern(pat)
		cols = append(cols, "id")
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx))
		args = append(args, idVal)
		idx++
	}

	allowed := make(map[string]models.FieldDef, len(col.Fields)+2)
	for _, f := range col.Fields {
		allowed[f.Name] = f
		if f.Type == "text" && f.AutogeneratePattern != "" {
			if val, exists := raw[f.Name]; !exists || val == nil || strings.TrimSpace(fmt.Sprint(val)) == "" {
				raw[f.Name] = services.GenerateFromPattern(f.AutogeneratePattern)
			}
		}
		if f.Type == "autodate" {
			delete(raw, f.Name)
		}
		if f.Required && f.Type != "autodate" {
			if val, exists := raw[f.Name]; !exists || val == nil || (f.Type == "text" && strings.TrimSpace(fmt.Sprint(val)) == "") {
				return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", fmt.Sprintf("field %q is required", f.Name))
			}
		}
	}
	allowed["email_visibility"] = models.FieldDef{Name: "email_visibility", Type: "boolean"}
	if claims != nil && claims.Role == "superuser" {
		allowed["verified"] = models.FieldDef{Name: "verified", Type: "boolean"}
	}

	coercedRecord := make(models.Record)
	for k, v := range raw {
		if k == "verified" && (claims == nil || claims.Role != "superuser") {
			continue
		}
		fieldDef, isAllowed := allowed[k]
		if !isAllowed || k == "id" || k == "email" || k == "password" || k == "password_hash" || k == "token_key" || v == nil {
			continue
		}
		coerced, coerceErr := services.CoerceFieldValue(fieldDef, v)
		if coerceErr != nil {
			return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", coerceErr.Error())
		}
		coercedRecord[k] = coerced
		cols = append(cols, fmt.Sprintf(`"%s"`, k))
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx))
		args = append(args, coerced)
		idx++
	}

	if h.records != nil {
		if err := h.records.VerifyFileReferencesNotHijacked(c.Request().Context(), col, coercedRecord, claims); err != nil {
			return response.Error(c, http.StatusForbidden, "FORBIDDEN", "cannot reference a protected file owned by another record")
		}
	}

	query := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s) RETURNING *`,
		authTableName(col), strings.Join(cols, ", "), strings.Join(placeholders, ", "))
	rows, err := h.pool.Query(c.Request().Context(), query, args...)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return response.Error(c, http.StatusConflict, "EMAIL_EXISTS", "email already registered")
		}
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	defer rows.Close()

	if !rows.Next() {
		var pgErr *pgconn.PgError
		if errors.As(rows.Err(), &pgErr) && pgErr.Code == "23505" {
			return response.Error(c, http.StatusConflict, "EMAIL_EXISTS", "email already registered")
		}
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create auth record")
	}
	descs := rows.FieldDescriptions()
	vals, _ := rows.Values()
	rec := make(models.Record, len(descs))
	for i, fd := range descs {
		name := string(fd.Name)
		if name == "password_hash" || name == "token_key" {
			continue
		}
		rec[name] = vals[i]
	}

	token, err := h.auth.GenerateCollectionToken(col.Name, fmt.Sprint(rec["id"]), email, "user")
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	ownerClaims := claims
	if ownerClaims == nil {
		ownerClaims = &services.AuthClaims{RecordID: fmt.Sprint(rec["id"]), Collection: col.Name, Email: email, Role: "user"}
	}
	return response.Created(c, map[string]any{"token": token, "record": services.VisibleRecord(col, ownerClaims, rec)})
}

// AuthWithPassword handles POST /api/collections/:name/auth-with-password for any Auth collection.
func (h *CollectionAuthController) AuthWithPassword(c echo.Context) error {
	col, err := h.collections.GetByName(c.Request().Context(), c.Param("name"))
	if err != nil {
		return response.Error(c, http.StatusNotFound, "COLLECTION_NOT_FOUND", "collection not found")
	}
	if col.Type != "auth" {
		return response.Error(c, http.StatusBadRequest, "NOT_AUTH_COLLECTION", "collection is not an auth collection")
	}

	var req struct {
		Identity string `json:"identity"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		email = strings.ToLower(strings.TrimSpace(req.Identity))
	}
	if email == "" || req.Password == "" {
		return response.Error(c, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid email or password")
	}

	rows, err := h.pool.Query(c.Request().Context(), fmt.Sprintf(`SELECT * FROM "%s" WHERE email = $1`, authTableName(col)), email)
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	defer rows.Close()

	if !rows.Next() {
		services.VerifyDummyPassword(req.Password)
		return response.Error(c, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid email or password")
	}
	descs := rows.FieldDescriptions()
	vals, _ := rows.Values()
	rec := make(models.Record, len(descs))
	var passHash string
	for i, fd := range descs {
		name := string(fd.Name)
		if name == "password_hash" {
			passHash, _ = vals[i].(string)
			continue
		}
		if name == "token_key" {
			continue
		}
		rec[name] = vals[i]
	}

	if passHash == "" {
		services.VerifyDummyPassword(req.Password)
		return response.Error(c, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid email or password")
	}
	ok, err := services.VerifyPassword(req.Password, passHash)
	if err != nil || !ok {
		return response.Error(c, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid email or password")
	}

	token, err := h.auth.GenerateCollectionToken(col.Name, fmt.Sprint(rec["id"]), email, "user")
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	ownerClaims := &services.AuthClaims{RecordID: fmt.Sprint(rec["id"]), Collection: col.Name, Email: email, Role: "user"}
	if exp := c.QueryParam("expand"); exp != "" && h.records != nil {
		h.records.ExpandRecords(c.Request().Context(), col, []models.Record{rec}, exp, ownerClaims)
	}
	visible := projectFields(services.VisibleRecord(col, ownerClaims, rec), c.QueryParam("fields"))
	return response.OK(c, map[string]any{"token": token, "record": visible})
}

// AuthRefresh handles POST /api/collections/:name/auth-refresh.
func (h *CollectionAuthController) AuthRefresh(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
	}
	col, err := h.collections.GetByName(c.Request().Context(), c.Param("name"))
	if err != nil {
		return response.Error(c, http.StatusNotFound, "COLLECTION_NOT_FOUND", "collection not found")
	}
	if claims.Collection != col.Name || claims.RecordID == "" || col.Type != "auth" {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "invalid collection session")
	}
	rows, err := h.pool.Query(c.Request().Context(), fmt.Sprintf(`SELECT * FROM "%s" WHERE id::text = $1`, authTableName(col)), claims.RecordID)
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	defer rows.Close()
	if !rows.Next() {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "account not found")
	}
	descs := rows.FieldDescriptions()
	vals, _ := rows.Values()
	rec := make(models.Record, len(descs))
	for i, fd := range descs {
		name := string(fd.Name)
		if name == "password_hash" || name == "token_key" {
			continue
		}
		rec[name] = vals[i]
	}
	email := fmt.Sprint(rec["email"])
	claims.Email, claims.Role = email, "user"
	idStr := claims.RecordID
	if idStr == "" {
		idStr = fmt.Sprint(claims.UserID)
	}
	token, err := h.auth.GenerateCollectionToken(col.Name, idStr, claims.Email, claims.Role)
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	if exp := c.QueryParam("expand"); exp != "" && h.records != nil {
		h.records.ExpandRecords(c.Request().Context(), col, []models.Record{rec}, exp, claims)
	}
	visible := projectFields(services.VisibleRecord(col, claims, rec), c.QueryParam("fields"))
	return response.OK(c, map[string]any{
		"token":      token,
		"record":     visible,
		"collection": col.Name,
		"id":         idStr,
		"email":      claims.Email,
	})
}
