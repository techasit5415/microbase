package routes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/techasit5415/microbase/internal/cache"
	"github.com/techasit5415/microbase/internal/config"
	"github.com/techasit5415/microbase/internal/controllers"
	"github.com/techasit5415/microbase/internal/hooks"
	"github.com/techasit5415/microbase/internal/middlewares"
	"github.com/techasit5415/microbase/internal/realtime"
	"github.com/techasit5415/microbase/internal/response"
	"github.com/techasit5415/microbase/internal/services"
	"github.com/techasit5415/microbase/internal/storage"
	"github.com/techasit5415/microbase/ui"
)

// Register attaches global middlewares, embedded UI, and API routes to Echo.
func Register(e *echo.Echo, pool *pgxpool.Pool, cacheStore *cache.SwitchableStore, cfg *config.Config) {
	e.Use(middleware.Recover())
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			h := c.Response().Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
			if c.IsTLS() || (services.GetCachedAppSettings().TrustedProxy.Enabled && c.Request().Header.Get("X-Forwarded-Proto") == "https") {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
			if strings.HasPrefix(c.Request().URL.Path, "/_/") {
				h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com data:; img-src 'self' data: blob: https:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
			} else {
				h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			}
			return next(c)
		}
	})
	if cfg != nil && strings.TrimSpace(cfg.Origins) != "" {
		allowed := make([]string, 0)
		for _, o := range strings.Split(cfg.Origins, ",") {
			if s := strings.TrimSpace(o); s != "" {
				allowed = append(allowed, s)
			}
		}
		e.Use(middleware.CORSWithConfig(middleware.CORSConfig{AllowOrigins: allowed}))
	} else {
		if cfg != nil && !cfg.Dev {
			slog.Warn("CORS_ORIGINS is not set; cross-origin browser requests are disabled")
		} else {
			slog.Warn("CORS_ORIGINS is not set; allowing wildcard CORS in development")
			e.Use(middleware.CORS())
		}
	}
	e.Use(middlewares.RequestLogger())

	// Embedded SvelteKit Admin Dashboard under /_/ (skipped when --no-ui / DISABLE_ADMIN_UI=true).
	if cfg == nil || !cfg.DisableAdminUI {
		ui.Register(e)
	}

	// Health endpoint.
	healthCtrl := controllers.NewHealthController(cacheStore)
	e.GET("/health", healthCtrl.Check)

	if pool != nil {
		middlewares.SetLogPool(pool)
		services.SetAuthOriginPool(pool)
		services.LoadAppSettingsFromDB(context.Background(), pool)
		middlewares.LoadRateLimitConfigFromDB(context.Background(), pool)
		middlewares.LoadLogSettingsFromDB(context.Background(), pool)
		autoBackupDSN := ""
		if cfg != nil {
			autoBackupDSN = cfg.DatabaseURL
		}
		services.StartCronScheduler(pool, services.WithAutoBackup("./backups", autoBackupDSN), services.WithCronAppConfig(cfg))
		hub := realtime.NewHub()
		webhookService := services.NewWebhookService(pool)
		colService := services.NewCollectionService(pool, cacheStore)
		recService := services.NewRecordService(pool, colService, hub, webhookService)
		authService := services.NewAuthService(pool, cfg.JWTSecret)
		apiKeyService := services.NewAPIKeyService(pool)
		authService.SetAPIKeyService(apiKeyService)
		hooksDir := "./mb_hooks"
		if cfg != nil && cfg.HooksDir != "" {
			hooksDir = cfg.HooksDir
		}
		hookEngine := hooks.NewEngine(pool)
		if err := hookEngine.LoadDir(hooksDir); err != nil {
			slog.Error("failed to load js hooks", "dir", hooksDir, "error", err)
		} else {
			recService.SetHooks(hookEngine)
			hookEngine.RegisterRoutes(e, middlewares.RateLimit(cacheStore, 100, time.Minute), middlewares.OptionalAuth(authService))
		}
		superService := services.NewSuperuserService(pool, authService, cacheStore)
		oauthService := services.NewOAuthService(pool, cacheStore, authService)
		oauthService.SetConfig(cfg)

		colCtrl := controllers.NewCollectionController(colService)
		schemaCtrl := controllers.NewSchemaController(colService)
		recCtrl := controllers.NewRecordController(recService, colService)
		colAuthCtrl := controllers.NewCollectionAuthController(pool, colService, authService)
		colAuthCtrl.SetRecordService(recService)
		superCtrl := controllers.NewSuperuserController(superService)
		apiKeyCtrl := controllers.NewAPIKeyController(apiKeyService)
		oauthCtrl := controllers.NewOAuthController(oauthService)
		oauthCtrl.SetCollectionServices(colService, recService)
		realtimeCtrl := controllers.NewRealtimeController(hub, recService, colService, authService)
		rpcSvc := services.NewRPCService(pool)
		bucketSvc := services.NewBucketService(pool)
		var savedS3 *storage.S3Config
		if cfg != nil && cfg.S3.Managed {
			savedS3 = &storage.S3Config{
				Enabled:        cfg.S3.Enabled,
				Endpoint:       cfg.S3.Endpoint,
				Bucket:         cfg.S3.Bucket,
				Region:         cfg.S3.Region,
				AccessKey:      cfg.S3.AccessKey,
				SecretKey:      cfg.S3.SecretKey,
				ForcePathStyle: cfg.S3.ForcePathStyle,
			}
		} else {
			var rawS3 string
			if err := pool.QueryRow(context.Background(), `SELECT value FROM _settings WHERE key = 's3_config'`).Scan(&rawS3); err == nil && rawS3 != "" {
				var s3Cfg storage.S3Config
				if json.Unmarshal([]byte(rawS3), &s3Cfg) == nil {
					if dec, decErr := services.DecryptSecret(s3Cfg.SecretKey); decErr != nil {
						slog.Error("failed to decrypt saved s3 secret_key", "error", decErr)
					} else {
						s3Cfg.SecretKey = dec
						savedS3 = &s3Cfg
					}
				}
			}
		}
		storageDir := "./storage"
		if cfg != nil && cfg.DataDir != "" {
			storageDir = cfg.DataDir
		}
		fileStorage := storage.NewSwitchableStorage(storageDir, savedS3)
		recCtrl.SetStorage(fileStorage)
		fileCtrl := controllers.NewFileController(fileStorage, authService)
		fileCtrl.SetAccessServices(colService, recService)
		supaCtrl := controllers.NewSupabaseController(rpcSvc, bucketSvc, colService, fileStorage, authService)
		systemCtrl := controllers.NewSystemController(pool)
		webhookCtrl := controllers.NewWebhookController(webhookService)
		openapiCtrl := controllers.NewOpenAPIController(colService)
		settingsCtrl := controllers.NewSettingsController(pool, cacheStore, fileStorage)
		settingsCtrl.SetConfig(cfg)
		toolsCtrl := controllers.NewAdminToolsController(pool)
		opsCtrl := controllers.NewOpsController(pool, "./backups")
		opsCtrl.SetConfig(cfg)
		opsCtrl.SetOnRestore(func(ctx context.Context) {
			if cacheStore != nil {
				_ = cacheStore.Flush(ctx)
			}
		})

		api := e.Group("/api", middlewares.RateLimit(cacheStore, 100, time.Minute), middlewares.OptionalAuth(authService))

		adminOnly := middlewares.RequireSuperuser(authService)

		// OpenAPI 3.0 Spec & Batch.
		api.GET("/openapi.json", openapiCtrl.Spec)
		api.GET("/settings/app", opsCtrl.GetAppSettings)
		api.PUT("/settings/app", opsCtrl.UpdateAppSettings, adminOnly)
		api.POST("/batch", toolsCtrl.Batch, middlewares.OptionalAuth(authService))

		// Superuser-only Settings, Backups, Crons, SQL.
		api.GET("/settings/redis", settingsCtrl.GetRedis, adminOnly)
		api.PUT("/settings/redis", settingsCtrl.UpdateRedis, adminOnly)
		api.GET("/settings/s3", settingsCtrl.GetS3, adminOnly)
		api.PUT("/settings/s3", settingsCtrl.UpdateS3, adminOnly)
		api.POST("/sql", toolsCtrl.ExecuteSQL, adminOnly)
		api.GET("/settings/mail", opsCtrl.GetMail, adminOnly)
		api.PUT("/settings/mail", opsCtrl.UpdateMail, adminOnly)
		api.POST("/settings/mail/test", opsCtrl.TestMail, adminOnly)
		api.GET("/backups", opsCtrl.ListBackups, adminOnly)
		api.POST("/backups", opsCtrl.CreateBackup, adminOnly)
		api.GET("/backups/:name", opsCtrl.DownloadBackup, adminOnly)
		api.DELETE("/backups/:name", opsCtrl.DeleteBackup, adminOnly)
		api.POST("/backups/upload", opsCtrl.UploadBackup, adminOnly)
		api.POST("/backups/:name/restore", opsCtrl.RestoreBackup, adminOnly)
		api.GET("/crons", opsCtrl.ListCrons, adminOnly)
		api.POST("/crons", opsCtrl.CreateCron, adminOnly)
		api.PATCH("/crons/:id", opsCtrl.UpdateCron, adminOnly)
		api.DELETE("/crons/:id", opsCtrl.DeleteCron, adminOnly)
		api.POST("/crons/:id/run", opsCtrl.RunCron, adminOnly)
		api.GET("/crons/:id/logs", opsCtrl.ListCronLogs, adminOnly)
		api.GET("/settings/ratelimits", opsCtrl.GetRateLimits, adminOnly)
		api.PUT("/settings/ratelimits", opsCtrl.UpdateRateLimits, adminOnly)
		api.GET("/settings/logs", opsCtrl.GetLogSettings, adminOnly)
		api.PUT("/settings/logs", opsCtrl.UpdateLogSettings, adminOnly)
		api.GET("/settings/database", opsCtrl.GetDatabase, adminOnly)
		api.POST("/settings/database/test", opsCtrl.TestDatabase, adminOnly)
		api.PUT("/settings/database", opsCtrl.UpdateDatabase, adminOnly)
		api.GET("/system/update/check", opsCtrl.CheckUpdate, adminOnly)
		api.POST("/system/update/apply", opsCtrl.ApplyUpdate, adminOnly)

		// Auth, Superusers & OAuth2/OIDC endpoints.
		authOriginCheck := middlewares.RequireAllowedOrigin()
		api.GET("/auth/methods", oauthCtrl.AuthMethods)
		// Authentication is collection-scoped. Use
		// /api/collections/:name/{register,auth-with-password,auth-refresh};
		// no implicit `users` collection or legacy /api/users surface exists.
		api.GET("/superusers/status", superCtrl.Status)
		api.GET("/superusers/me", superCtrl.Me, adminOnly)
		api.POST("/superusers/setup", superCtrl.Setup, authOriginCheck)
		api.POST("/superusers/login", superCtrl.Login, authOriginCheck)
		api.POST("/superusers/refresh", superCtrl.Refresh, adminOnly, authOriginCheck)
		api.POST("/collections/_superusers/auth-with-password", superCtrl.Login, authOriginCheck)
		api.POST("/collections/_superusers/auth-refresh", superCtrl.Refresh, adminOnly, authOriginCheck)
		api.POST("/admins/auth-with-password", superCtrl.Login, authOriginCheck)
		api.POST("/superusers/logout", superCtrl.Logout, authOriginCheck)
		api.POST("/superusers", superCtrl.Create, adminOnly)
		api.PATCH("/superusers/:id", superCtrl.Update, adminOnly)
		api.DELETE("/superusers/:id", superCtrl.Delete, adminOnly)
		api.GET("/api-keys", apiKeyCtrl.List, adminOnly)
		api.POST("/api-keys", apiKeyCtrl.Create, adminOnly)
		api.PATCH("/api-keys/:id", apiKeyCtrl.Update, adminOnly)
		api.DELETE("/api-keys/:id", apiKeyCtrl.Delete, adminOnly)
		api.GET("/auth/oauth/:provider", oauthCtrl.Start)
		api.GET("/auth/oauth/:provider/callback", oauthCtrl.Callback)
		api.POST("/auth/oauth/exchange", oauthCtrl.Exchange, authOriginCheck)

		// OAuth2/OIDC Provider Admin Configuration.
		api.GET("/oauth/providers", oauthCtrl.ListProviders, adminOnly)
		api.PUT("/oauth/providers/:name", oauthCtrl.UpdateProvider, adminOnly)

		// Webhooks, Realtime SSE, File Storage, System Tables, Logs.
		api.GET("/webhooks", webhookCtrl.List, adminOnly)
		api.POST("/webhooks", webhookCtrl.Create, adminOnly)
		api.PUT("/webhooks/:id", webhookCtrl.Update, adminOnly)
		api.PATCH("/webhooks/:id", webhookCtrl.Toggle, adminOnly)
		api.POST("/webhooks/:id/test", webhookCtrl.Test, adminOnly)
		api.GET("/webhooks/:id/logs", webhookCtrl.ListLogs, adminOnly)
		api.POST("/webhooks/:id/logs/:logId/replay", webhookCtrl.ReplayLog, adminOnly)
		api.DELETE("/webhooks/:id", webhookCtrl.Delete, adminOnly)
		api.GET("/realtime", realtimeCtrl.Stream, middlewares.OptionalAuth(authService))
		api.POST("/realtime", realtimeCtrl.Subscribe, middlewares.OptionalAuth(authService))
		api.POST("/realtime/broadcast", realtimeCtrl.Broadcast, middlewares.RequireAuth(authService))
		api.GET("/realtime/presence/:channel", realtimeCtrl.PresenceList, middlewares.RequireAuth(authService))
		api.POST("/realtime/presence/:channel", realtimeCtrl.PresenceTrack, middlewares.RequireAuth(authService))
		api.GET("/keys", apiKeyCtrl.List, adminOnly)
		api.POST("/keys", apiKeyCtrl.Create, adminOnly)
		api.DELETE("/keys/:id", apiKeyCtrl.Delete, adminOnly)
		api.GET("/rpc", supaCtrl.ListRPC, adminOnly)
		api.POST("/rpc", supaCtrl.UpsertRPC, adminOnly)
		api.DELETE("/rpc/:fn", supaCtrl.DeleteRPC, adminOnly)
		api.POST("/rpc/:fn", supaCtrl.CallRPC)
		e.POST("/rest/v1/rpc/:fn", supaCtrl.CallRPC, middlewares.RateLimit(cacheStore, 100, time.Minute), middlewares.OptionalAuth(authService))
		api.GET("/storage/buckets", supaCtrl.ListBuckets, adminOnly)
		api.POST("/storage/buckets", supaCtrl.UpsertBucket, adminOnly)
		api.PUT("/storage/buckets/:bucket", supaCtrl.UpsertBucket, adminOnly)
		api.DELETE("/storage/buckets/:bucket", supaCtrl.DeleteBucket, adminOnly)
		api.POST("/storage/buckets/:bucket/objects", supaCtrl.UploadBucketObject)
		api.GET("/storage/buckets/:bucket/objects/*", supaCtrl.ServeBucketObject)
		api.DELETE("/storage/buckets/:bucket/objects/*", supaCtrl.DeleteBucketObject)
		api.POST("/storage/buckets/:bucket/sign", supaCtrl.SignBucketObject)
		api.POST("/files", fileCtrl.Upload, middlewares.RequireAuth(authService))
		api.POST("/files/token", fileCtrl.CreateToken, middlewares.RequireAuth(authService))
		api.GET("/files/:filename", fileCtrl.Serve)
		api.GET("/files/:collection/:recordId/:filename", fileCtrl.Serve)
		api.GET("/system/:table", systemCtrl.List, adminOnly)
		api.POST("/system/:table", systemCtrl.Create, adminOnly)
		api.PATCH("/system/:table/:id", systemCtrl.Update, adminOnly)
		api.DELETE("/system/:table/:id", systemCtrl.Delete, adminOnly)
		api.GET("/logs", func(c echo.Context) error {
			page, _ := strconv.Atoi(c.QueryParam("page"))
			if page < 1 {
				page = 1
			}
			perPageStr := c.QueryParam("per_page")
			if perPageStr == "" {
				perPageStr = c.QueryParam("perPage")
			}
			perPage, _ := strconv.Atoi(perPageStr)
			if perPage < 1 {
				perPage = 30
			}
			if perPage > 200 {
				perPage = 200
			}
			search := c.QueryParam("search")
			if search == "" {
				search = c.QueryParam("q")
			}
			items, total := middlewares.QueryLogs(c.Request().Context(), page, perPage, search)
			totalPages := int((total + int64(perPage) - 1) / int64(perPage))
			if totalPages < 1 {
				totalPages = 1
			}
			return c.JSON(200, map[string]any{
				"page":        page,
				"per_page":    perPage,
				"total_items": total,
				"total_pages": totalPages,
				"items":       items,
			})
		}, adminOnly)
		api.DELETE("/logs", opsCtrl.ClearLogs, adminOnly)

		// Collections & Schema Portability.
		api.GET("/collections", colCtrl.List, adminOnly)
		api.POST("/collections", colCtrl.Create, adminOnly)
		api.GET("/collections/:name", colCtrl.Get, adminOnly)
		api.PATCH("/collections/:name", colCtrl.Update, adminOnly)
		api.DELETE("/collections/:name", colCtrl.Delete, adminOnly)
		api.POST("/collections/:name/truncate", colCtrl.Truncate, adminOnly)
		api.POST("/collections/:name/duplicate", colCtrl.Duplicate, adminOnly)
		api.GET("/schema/export", schemaCtrl.Export, adminOnly)
		api.POST("/schema/import", schemaCtrl.Import, adminOnly)
		api.GET("/schema/types.ts", supaCtrl.GenerateTypes, adminOnly)

		// Dynamic Records & Search (with OptionalAuth for API Rules enforcement).
		recGroup := api.Group("/collections/:name", middlewares.OptionalAuth(authService))
		recGroup.GET("/records", recCtrl.List)
		recGroup.POST("/records", recCtrl.Create)
		recGroup.GET("/records/:id", recCtrl.Get)
		recGroup.PATCH("/records/:id", recCtrl.Update)
		recGroup.POST("/records/:id/atomic", recCtrl.Atomic)
		recGroup.DELETE("/records/:id", recCtrl.Delete)
		recGroup.POST("/search/vector", recCtrl.VectorSearch)
		recGroup.GET("/auth-methods", oauthCtrl.CollectionAuthMethods)
		recGroup.POST("/auth-with-oauth2", oauthCtrl.AuthWithOAuth2, authOriginCheck)
		recGroup.POST("/register", colAuthCtrl.Register, authOriginCheck)
		recGroup.POST("/auth-with-password", colAuthCtrl.AuthWithPassword, authOriginCheck)
		recGroup.POST("/auth-refresh", colAuthCtrl.AuthRefresh, authOriginCheck)
	} else {
		e.GET("/api/superusers/status", func(c echo.Context) error {
			return response.OK(c, map[string]any{
				"has_superuser":      false,
				"database_connected": false,
				"message":            "PostgreSQL is not connected. Set DATABASE_URL in microbase.conf or pass --db and restart Microbase.",
			})
		})
		e.Any("/api/*", func(c echo.Context) error {
			return response.Error(c, http.StatusServiceUnavailable, "DATABASE_NOT_CONFIGURED",
				"PostgreSQL is not connected. Set DATABASE_URL in microbase.conf or pass --db and restart Microbase.")
		})
	}
}
