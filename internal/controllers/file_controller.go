package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
	"github.com/techasit5415/microbase/internal/storage"
)

const maxUploadBytes = 20 << 20 // 20 MiB hard ceiling

// FileController handles file uploads, downloads, short-lived file tokens, and PocketBase-style ?thumb= resizing.
type FileController struct {
	storage     *storage.SwitchableStorage
	auth        *services.AuthService
	collections *services.CollectionService
	records     *services.RecordService
}

func NewFileController(store *storage.SwitchableStorage, auth ...*services.AuthService) *FileController {
	var authSvc *services.AuthService
	if len(auth) > 0 {
		authSvc = auth[0]
	}
	return &FileController{storage: store, auth: authSvc}
}

// SetAccessServices binds CollectionService and RecordService so file downloads enforce record-level View API rules (BOLA protection).
func (h *FileController) SetAccessServices(colSvc *services.CollectionService, recSvc *services.RecordService) {
	h.collections = colSvc
	h.records = recSvc
}

// CreateToken handles POST /api/files/token — mints a 2-minute signed token for protected file downloads.
func (h *FileController) CreateToken(c echo.Context) error {
	claims := middlewares.GetAuthClaims(c)
	if claims == nil || h.auth == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required to generate a file token")
	}
	tok, err := h.auth.GenerateFileToken(claims)
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "TOKEN_ERROR", err.Error())
	}
	return response.OK(c, map[string]any{"token": tok})
}

func (h *FileController) Upload(c echo.Context) error {
	if h.auth != nil && middlewares.GetAuthClaims(c) == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required to upload files")
	}
	fileHeader, err := c.FormFile("file")
	if err != nil {
		return response.Error(c, http.StatusBadRequest, "MISSING_FILE", "form field 'file' is required")
	}
	if fileHeader.Size > maxUploadBytes {
		return response.Error(c, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds 20MB limit")
	}

	src, err := fileHeader.Open()
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	defer src.Close()

	data, err := io.ReadAll(io.LimitReader(src, maxUploadBytes+1))
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
	if int64(len(data)) > maxUploadBytes {
		return response.Error(c, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds 20MB limit")
	}

	contentType := fileHeader.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}

	prefix := randomHex(8)
	safeName := filepath.Base(fileHeader.Filename)
	storedName := fmt.Sprintf("%s_%s", prefix, safeName)

	if err := h.storage.Save(c.Request().Context(), storedName, contentType, data); err != nil {
		return response.Error(c, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
	}

	return response.Created(c, map[string]any{
		"filename":     storedName,
		"url":          "/api/files/" + storedName,
		"size":         len(data),
		"content_type": contentType,
		"backend":      h.storage.Backend(),
	})
}

// Serve handles GET /api/files/:filename with optional ?token=... validation and ?thumb=WxH[f|t|b] on-the-fly resizing + caching.
func (h *FileController) Serve(c echo.Context) error {
	c.Response().Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Content-Disposition", "attachment")
	c.Response().Header().Set("Cache-Control", "private, no-store")
	safeName := filepath.Base(c.Param("filename"))
	if safeName == "." || safeName == "/" || safeName == "" {
		return response.Error(c, http.StatusBadRequest, "INVALID_FILENAME", "invalid filename")
	}

	// A download must always carry either a short-lived file token or an
	// authenticated session.  Never let a client-declared `protected` flag
	// decide whether access control applies.
	var callerClaims *services.AuthClaims
	fileTok := strings.TrimSpace(c.QueryParam("token"))
	claims := middlewares.GetAuthClaims(c)
	if fileTok != "" && h.auth != nil {
		validated, err := h.auth.ValidateFileTokenWithContext(c.Request().Context(), fileTok)
		if err != nil {
			return response.Error(c, http.StatusForbidden, "INVALID_FILE_TOKEN", "invalid or expired file token")
		}
		callerClaims = validated
	} else if h.auth == nil || claims == nil {
		return response.Error(c, http.StatusUnauthorized, "UNAUTHORIZED", "authentication or valid file token required")
	} else {
		callerClaims = claims
	}

	if callerClaims.Role == "superuser" && !services.IsSuperuserIPAllowed(services.RealClientIP(c)) {
		return response.Error(c, http.StatusForbidden, "IP_NOT_ALLOWED", "superuser access is restricted")
	}

	// Enforce record-level BOLA / View API rules when the file is referenced by any collection record.
	if err := h.authorizeFileRecordAccess(c.Request().Context(), safeName, c.Param("collection"), c.Param("recordId"), callerClaims); err != nil {
		return response.Error(c, http.StatusForbidden, "FORBIDDEN", "access denied by record view api rule")
	}
	if collection, recordID := c.Param("collection"), c.Param("recordId"); collection != "" && recordID != "" && h.records != nil && h.collections != nil {
		col, err := h.collections.GetByName(c.Request().Context(), collection)
		if err != nil {
			return response.Error(c, http.StatusNotFound, "FILE_NOT_FOUND", "file not found")
		}
		record, err := h.records.GetByID(c.Request().Context(), collection, recordID, callerClaims)
		if err != nil || !recordReferencesFile(col, record, safeName, callerClaims) {
			return response.Error(c, http.StatusNotFound, "FILE_NOT_FOUND", "file not found")
		}
	}

	thumbSpec := strings.TrimSpace(c.QueryParam("thumb"))
	if thumbSpec != "" {
		if w, hDim, mode, ok := parseThumbSpec(thumbSpec); ok {
			cacheKey := fmt.Sprintf("thumb_%dx%d%s_%s", w, hDim, mode, safeName)
			if cachedRC, cachedCT, err := h.storage.Open(c.Request().Context(), cacheKey); err == nil {
				defer cachedRC.Close()
				c.Response().Header().Set("Cache-Control", "private, no-store")
				return c.Stream(http.StatusOK, cachedCT, cachedRC)
			}

			rc, contentType, err := h.storage.Open(c.Request().Context(), safeName)
			if errors.Is(err, storage.ErrFileNotFound) {
				return response.Error(c, http.StatusNotFound, "FILE_NOT_FOUND", "file not found")
			}
			if err != nil {
				return response.Error(c, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
			}
			defer rc.Close()

			if strings.HasPrefix(contentType, "image/") {
				if resized, outCT, ok := resizeImageMode(rc, w, hDim, mode); ok {
					_ = h.storage.Save(c.Request().Context(), cacheKey, outCT, resized)
					c.Response().Header().Set("Cache-Control", "private, no-store")
					return c.Blob(http.StatusOK, outCT, resized)
				}
			}
		}
	}

	rc, contentType, err := h.storage.Open(c.Request().Context(), safeName)
	if errors.Is(err, storage.ErrFileNotFound) {
		return response.Error(c, http.StatusNotFound, "FILE_NOT_FOUND", "file not found")
	}
	if err != nil {
		return response.Error(c, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
	}
	defer rc.Close()

	return c.Stream(http.StatusOK, contentType, rc)
}

func recordReferencesFile(col *models.Collection, record models.Record, filename string, claims *services.AuthClaims) bool {
	var matches func(any) bool
	matches = func(value any) bool {
		switch v := value.(type) {
		case string:
			if v == filename {
				return true
			}
			u, err := url.Parse(v)
			return err == nil && u.Scheme == "" && u.Host == "" && u.Path == "/api/files/"+filename
		case []any:
			for _, item := range v {
				if matches(item) {
					return true
				}
			}
		case []string:
			for _, item := range v {
				if matches(item) {
					return true
				}
			}
		}
		return false
	}
	for _, field := range col.Fields {
		if field.Type == "file" && (!field.Hidden || claims.Role == "superuser") && matches(record[field.Name]) {
			return true
		}
	}
	return false
}

// allowedThumbDims limits on-the-fly thumbnail generation to safe preset dimensions to prevent CPU/disk exhaustion.
var allowedThumbDims = map[int]bool{
	0: true, 32: true, 48: true, 50: true, 64: true, 80: true, 100: true,
	120: true, 128: true, 150: true, 200: true, 256: true, 300: true,
	400: true, 480: true, 512: true, 600: true, 640: true, 800: true, 1024: true,
}

// parseThumbSpec parses PocketBase-style thumb specs: WxH (center crop), WxHf (fit), WxHt (top crop), WxHb (bottom crop), 0xH, Wx0.
func parseThumbSpec(spec string) (int, int, string, bool) {
	s := strings.ToLower(strings.TrimSpace(spec))
	mode := ""
	if strings.HasSuffix(s, "f") || strings.HasSuffix(s, "t") || strings.HasSuffix(s, "b") {
		mode = s[len(s)-1:]
		s = s[:len(s)-1]
	}
	parts := strings.Split(s, "x")
	if len(parts) != 2 {
		return 0, 0, "", false
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w < 0 || h < 0 || (w == 0 && h == 0) || !allowedThumbDims[w] || !allowedThumbDims[h] {
		return 0, 0, "", false
	}
	return w, h, mode, true
}

func resizeImage(r io.Reader, targetW, targetH int) ([]byte, string, bool) {
	return resizeImageMode(r, targetW, targetH, "")
}

func resizeImageMode(r io.Reader, targetW, targetH int, mode string) ([]byte, string, bool) {
	raw, err := io.ReadAll(io.LimitReader(r, maxUploadBytes+1))
	if err != nil || int64(len(raw)) > maxUploadBytes {
		return nil, "", false
	}
	// Pre-check image dimensions via DecodeConfig before full decode to prevent decompression bomb OOM (MED-05).
	const maxSourcePixels = 20_000_000 // 20 MP ceiling
	cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(raw))
	if cfgErr != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxSourcePixels {
		return nil, "", false
	}
	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", false
	}
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, "", false
	}

	cropX, cropY, cropW, cropH := sb.Min.X, sb.Min.Y, srcW, srcH
	if targetW == 0 {
		targetW = max(1, srcW*targetH/srcH)
	} else if targetH == 0 {
		targetH = max(1, srcH*targetW/srcW)
	} else if mode == "f" {
		// Fit inside WxH preserving aspect ratio without cropping
		scaleW := float64(targetW) / float64(srcW)
		scaleH := float64(targetH) / float64(srcH)
		scale := scaleW
		if scaleH < scale {
			scale = scaleH
		}
		targetW = max(1, int(float64(srcW)*scale+0.5))
		targetH = max(1, int(float64(srcH)*scale+0.5))
	} else {
		// Crop to match target aspect ratio (center default, or top 't', or bottom 'b')
		srcRatio := float64(srcW) / float64(srcH)
		dstRatio := float64(targetW) / float64(targetH)
		if srcRatio > dstRatio {
			cropW = max(1, int(float64(srcH)*dstRatio+0.5))
			cropX = sb.Min.X + (srcW-cropW)/2
		} else if srcRatio < dstRatio {
			cropH = max(1, int(float64(srcW)/dstRatio+0.5))
			switch mode {
			case "t":
				cropY = sb.Min.Y
			case "b":
				cropY = sb.Min.Y + (srcH - cropH)
			default:
				cropY = sb.Min.Y + (srcH-cropH)/2
			}
		}
	}

	if targetW < 1 || targetH < 1 || targetW > 2048 || targetH > 2048 {
		return nil, "", false
	}

	// Bilinear resampling for crisp thumbnails
	dst := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	xRatio := float64(cropW) / float64(targetW)
	yRatio := float64(cropH) / float64(targetH)
	for y := 0; y < targetH; y++ {
		sy := float64(cropY) + (float64(y)+0.5)*yRatio - 0.5
		y0 := int(sy)
		if y0 < sb.Min.Y {
			y0 = sb.Min.Y
		}
		y1 := min(y0+1, sb.Max.Y-1)
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		}
		for x := 0; x < targetW; x++ {
			sx := float64(cropX) + (float64(x)+0.5)*xRatio - 0.5
			x0 := int(sx)
			if x0 < sb.Min.X {
				x0 = sb.Min.X
			}
			x1 := min(x0+1, sb.Max.X-1)
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			}
			c00 := color.NRGBAModel.Convert(src.At(x0, y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(x1, y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(x0, y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(x1, y1)).(color.NRGBA)
			dst.Set(x, y, color.NRGBA{
				R: bilerp(c00.R, c10.R, c01.R, c11.R, fx, fy),
				G: bilerp(c00.G, c10.G, c01.G, c11.G, fx, fy),
				B: bilerp(c00.B, c10.B, c01.B, c11.B, fx, fy),
				A: bilerp(c00.A, c10.A, c01.A, c11.A, fx, fy),
			})
		}
	}

	var buf bytes.Buffer
	if format == "png" {
		if err := png.Encode(&buf, dst); err != nil {
			return nil, "", false
		}
		return buf.Bytes(), "image/png", true
	}
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, "", false
	}
	return buf.Bytes(), "image/jpeg", true
}

func bilerp(c00, c10, c01, c11 uint8, fx, fy float64) uint8 {
	top := float64(c00)*(1-fx) + float64(c10)*fx
	bot := float64(c01)*(1-fx) + float64(c11)*fx
	v := top*(1-fy) + bot*fy
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v + 0.5)
}

var thumbCacheKeyRe = regexp.MustCompile(`^thumb_\d+x\d+[ftb]?_(.+)$`)

func unwrapThumbFilename(name string) string {
	for {
		m := thumbCacheKeyRe.FindStringSubmatch(name)
		if len(m) != 2 {
			return name
		}
		name = m[1]
	}
}

func (h *FileController) authorizeFileRecordAccess(ctx context.Context, filename, explicitCol, explicitRecID string, claims *services.AuthClaims) error {
	if claims != nil && claims.Role == "superuser" {
		return nil
	}
	if h.collections == nil || h.records == nil {
		return nil
	}
	targetFile := unwrapThumbFilename(filename)
	if explicitCol != "" && explicitRecID != "" {
		rec, err := h.records.GetByID(ctx, explicitCol, explicitRecID, claims)
		if err != nil {
			return services.ErrForbidden
		}
		col, err := h.collections.GetByName(ctx, explicitCol)
		if err != nil {
			return services.ErrForbidden
		}
		if !recordReferencesFilename(col.Fields, rec, targetFile) {
			return services.ErrForbidden
		}
		return nil
	}

	cols, err := h.collections.List(ctx)
	if err != nil {
		// Fail-closed on database/schema lookup error (NEW-04).
		return services.ErrForbidden
	}
	referenced := false
	for _, col := range cols {
		var fileFields []string
		for _, f := range col.Fields {
			if f.Type == "file" {
				fileFields = append(fileFields, f.Name)
			}
		}
		if len(fileFields) == 0 {
			continue
		}
		matchingIDs, findErr := h.records.FindRecordIDsReferencingFile(ctx, col.Name, fileFields, targetFile)
		if findErr != nil || len(matchingIDs) == 0 {
			continue
		}
		referenced = true
		for _, recID := range matchingIDs {
			if _, viewErr := h.records.GetByID(ctx, col.Name, recID, claims); viewErr == nil {
				return nil
			}
		}
	}
	if referenced {
		return services.ErrForbidden
	}
	return nil
}

func recordReferencesFilename(fields []models.FieldDef, rec models.Record, filename string) bool {
	for _, f := range fields {
		if f.Type != "file" {
			continue
		}
		switch v := rec[f.Name].(type) {
		case string:
			if v == filename || strings.HasSuffix(v, "/"+filename) {
				return true
			}
		case []any:
			for _, item := range v {
				s := fmt.Sprint(item)
				if s == filename || strings.HasSuffix(s, "/"+filename) {
					return true
				}
			}
		case []string:
			for _, s := range v {
				if s == filename || strings.HasSuffix(s, "/"+filename) {
					return true
				}
			}
		}
	}
	return false
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
