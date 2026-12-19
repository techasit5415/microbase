package controllers

import (
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
	"github.com/techasit5415/microbase/internal/storage"
)

// SupabaseController exposes Supabase-style RPC, Storage Buckets, Presigned URLs, and TS Typegen.
type SupabaseController struct {
	rpc         *services.RPCService
	buckets     *services.BucketService
	collections *services.CollectionService
	storage     *storage.SwitchableStorage
	auth        *services.AuthService
}

func NewSupabaseController(
	rpc *services.RPCService,
	buckets *services.BucketService,
	collections *services.CollectionService,
	store *storage.SwitchableStorage,
	auth *services.AuthService,
) *SupabaseController {
	return &SupabaseController{
		rpc:         rpc,
		buckets:     buckets,
		collections: collections,
		storage:     store,
		auth:        auth,
	}
}

// --- Database RPC ---

func (h *SupabaseController) ListRPC(c echo.Context) error {
	items, err := h.rpc.List(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"items": items})
}

func (h *SupabaseController) UpsertRPC(c echo.Context) error {
	var req services.RPCFunction
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid rpc registration payload")
	}
	fn, err := h.rpc.Upsert(c.Request().Context(), req)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, fn)
}

func (h *SupabaseController) DeleteRPC(c echo.Context) error {
	if err := h.rpc.Delete(c.Request().Context(), c.Param("fn")); err != nil {
		if errors.Is(err, services.ErrRPCNotFound) {
			return response.Error(c, http.StatusNotFound, "NOT_FOUND", "rpc function not found")
		}
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"deleted": c.Param("fn")})
}

func (h *SupabaseController) CallRPC(c echo.Context) error {
	var payload map[string]any
	if c.Request().ContentLength > 0 {
		if err := c.Bind(&payload); err != nil {
			return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid rpc arguments")
		}
	}
	res, err := h.rpc.Call(c.Request().Context(), c.Param("fn"), payload, middlewares.GetAuthClaims(c))
	switch {
	case errors.Is(err, services.ErrRPCNotFound):
		return response.Error(c, http.StatusNotFound, "RPC_NOT_FOUND", err.Error())
	case errors.Is(err, services.ErrRPCForbidden):
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", err.Error())
	case errors.Is(err, services.ErrInvalidInput):
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	case err != nil:
		return response.Error(c, http.StatusBadRequest, "RPC_ERROR", err.Error())
	}
	return response.OK(c, res)
}

// --- Storage Buckets & Presigned URLs ---

func (h *SupabaseController) ListBuckets(c echo.Context) error {
	items, err := h.buckets.List(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"items": items})
}

func (h *SupabaseController) UpsertBucket(c echo.Context) error {
	var req services.StorageBucket
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid bucket payload")
	}
	if name := strings.TrimSpace(c.Param("bucket")); name != "" && req.Name == "" {
		req.Name = name
	}
	b, err := h.buckets.Upsert(c.Request().Context(), req)
	if errors.Is(err, services.ErrInvalidInput) {
		return response.Error(c, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, b)
}

func (h *SupabaseController) DeleteBucket(c echo.Context) error {
	if err := h.buckets.Delete(c.Request().Context(), c.Param("bucket")); err != nil {
		if errors.Is(err, services.ErrBucketNotFound) {
			return response.Error(c, http.StatusNotFound, "NOT_FOUND", "bucket not found")
		}
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"deleted": c.Param("bucket")})
}

func (h *SupabaseController) UploadBucketObject(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required to upload objects")
	}
	bucket, err := h.buckets.Get(c.Request().Context(), c.Param("bucket"))
	if errors.Is(err, services.ErrBucketNotFound) {
		return response.Error(c, http.StatusNotFound, "BUCKET_NOT_FOUND", "bucket not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}

	fh, err := c.FormFile("file")
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "MISSING_FILE", "form field 'file' is required")
	}
	if fh.Size > bucket.MaxFileSize {
		return response.Error(c, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds bucket max_file_size")
	}
	src, err := fh.Open()
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	defer src.Close()
	data, err := io.ReadAll(io.LimitReader(src, bucket.MaxFileSize+1))
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	if int64(len(data)) > bucket.MaxFileSize {
		return response.Error(c, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds bucket max_file_size")
	}

	detectedMIME := http.DetectContentType(data)
	if err := services.CheckBucketMIME(bucket.AllowedMimeTypes, detectedMIME); err != nil {
		return response.Error(c, http.StatusUnsupportedMediaType, "MIME_NOT_ALLOWED", err.Error())
	}

	rawKey := strings.TrimSpace(c.FormValue("path"))
	if rawKey == "" {
		rawKey = randomHex(8) + "_" + path.Base(fh.Filename)
	}
	objKey, err := services.ValidateBucketObjectKey(rawKey)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_KEY", err.Error())
	}

	storageKey := "buckets/" + bucket.Name + "/" + objKey
	if err := h.storage.Save(c.Request().Context(), storageKey, detectedMIME, data); err != nil {
		return response.Error(c, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
	}
	return response.Created(c, map[string]any{
		"bucket":       bucket.Name,
		"path":         objKey,
		"url":          "/api/storage/buckets/" + bucket.Name + "/objects/" + objKey,
		"size":         len(data),
		"content_type": detectedMIME,
		"backend":      h.storage.Backend(),
	})
}

func (h *SupabaseController) ServeBucketObject(c echo.Context) error {
	c.Response().Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Content-Disposition", "attachment")

	bucket, err := h.buckets.Get(c.Request().Context(), c.Param("bucket"))
	if errors.Is(err, services.ErrBucketNotFound) {
		return response.Error(c, http.StatusNotFound, "BUCKET_NOT_FOUND", "bucket not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}

	if !bucket.Public {
		claims := middlewares.GetAuthClaims(c)
		if tok := strings.TrimSpace(c.QueryParam("token")); tok != "" && h.auth != nil {
			parsed, tokErr := h.auth.ValidateFileToken(tok)
			if tokErr != nil || h.auth.VerifySession(c.Request().Context(), parsed) != nil {
				return response.Error(c, http.StatusForbidden, "INVALID_FILE_TOKEN", "invalid or expired token")
			}
			claims = parsed
		}
		if claims == nil {
			return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required for private bucket")
		}
		c.Response().Header().Set("Cache-Control", "private, no-store")
	}

	objKey, err := services.ValidateBucketObjectKey(c.Param("*"))
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_KEY", err.Error())
	}
	storageKey := "buckets/" + bucket.Name + "/" + objKey
	rc, contentType, err := h.storage.Open(c.Request().Context(), storageKey)
	if err != nil {
		return response.Error(c, http.StatusNotFound, "NOT_FOUND", "object not found")
	}
	defer rc.Close()
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return c.Stream(http.StatusOK, contentType, rc)
}

func (h *SupabaseController) DeleteBucketObject(c echo.Context) error {
	if middlewares.GetAuthClaims(c) == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
	}
	bucket, err := h.buckets.Get(c.Request().Context(), c.Param("bucket"))
	if errors.Is(err, services.ErrBucketNotFound) {
		return response.Error(c, http.StatusNotFound, "BUCKET_NOT_FOUND", "bucket not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	objKey, err := services.ValidateBucketObjectKey(c.Param("*"))
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_KEY", err.Error())
	}
	storageKey := "buckets/" + bucket.Name + "/" + objKey
	if err := h.storage.Delete(c.Request().Context(), storageKey); err != nil {
		return response.Error(c, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"deleted": objKey})
}

func (h *SupabaseController) SignBucketObject(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
	}
	bucket, err := h.buckets.Get(c.Request().Context(), c.Param("bucket"))
	if errors.Is(err, services.ErrBucketNotFound) {
		return response.Error(c, http.StatusNotFound, "BUCKET_NOT_FOUND", "bucket not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	var req struct {
		Path       string `json:"path"`
		Method     string `json:"method"`     // "GET" | "PUT"
		ExpiresIn  int    `json:"expires_in"` // seconds (max 3600)
	}
	if err := c.Bind(&req); err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_JSON", "invalid sign payload")
	}
	objKey, err := services.ValidateBucketObjectKey(req.Path)
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "INVALID_KEY", err.Error())
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	ttl := time.Duration(req.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if ttl > time.Hour {
		ttl = time.Hour
	}

	storageKey := "buckets/" + bucket.Name + "/" + objKey
	signedURL, err := h.storage.PresignURL(method, storageKey, ttl)
	if errors.Is(err, storage.ErrPresignUnsupported) {
		if method != http.MethodGet {
			return response.Error(c, http.StatusBadRequest, "S3_REQUIRED", "presigned PUT uploads require S3 storage backend")
		}
		tok, tokErr := h.auth.GenerateFileToken(claims)
		if tokErr != nil {
			return response.Error(c, http.StatusInternalServerError, "TOKEN_ERROR", tokErr.Error())
		}
		return response.OK(c, map[string]any{
			"url":     "/api/storage/buckets/" + bucket.Name + "/objects/" + objKey + "?token=" + tok,
			"method":  "GET",
			"backend": "local",
		})
	}
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "SIGN_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{
		"url":        signedURL,
		"method":     method,
		"expires_in": int(ttl.Seconds()),
		"backend":    "s3",
	})
}

// --- TypeScript Type Generator ---

func (h *SupabaseController) GenerateTypes(c echo.Context) error {
	cols, err := h.collections.List(c.Request().Context())
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	ts := services.GenerateTypeScriptTypes(cols)
	c.Response().Header().Set("Content-Type", "text/typescript; charset=utf-8")
	return c.String(http.StatusOK, ts)
}
