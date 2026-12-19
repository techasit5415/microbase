package hooks

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestHooksBeforeCreateMutateAndAbort(t *testing.T) {
	eng := NewEngine(nil)
	err := eng.LoadScript("posts.js", `
		onRecordBeforeCreate("posts", (e) => {
			if (!e.data.title || e.data.title === "forbidden") {
				throw new Error("title is not allowed");
			}
			e.data.slug = e.data.title.toLowerCase().replace(" ", "-");
		});
	`)
	if err != nil {
		t.Fatalf("LoadScript failed: %v", err)
	}

	// Valid payload gets mutated
	data := map[string]any{"title": "Hello World"}
	if err := eng.RunBefore("beforeCreate", "posts", map[string]any{"collection": "posts", "data": data}); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if data["slug"] != "hello-world" {
		t.Fatalf("expected mutated slug 'hello-world', got %v", data["slug"])
	}

	// Forbidden payload aborts with custom error
	bad := map[string]any{"title": "forbidden"}
	err = eng.RunBefore("beforeCreate", "posts", map[string]any{"collection": "posts", "data": bad})
	if err == nil || !strings.Contains(err.Error(), "title is not allowed") {
		t.Fatalf("expected custom abort error, got %v", err)
	}
}

func TestHooksCustomRoute(t *testing.T) {
	eng := NewEngine(nil)
	err := eng.LoadScript("routes.js", `
		routerAdd("GET", "/api/custom/ping", (c) => {
			return { pong: true, who: c.query("name") || "guest" };
		});
	`)
	if err != nil {
		t.Fatalf("LoadScript failed: %v", err)
	}

	ec := echo.New()
	eng.RegisterRoutes(ec)

	req := httptest.NewRequest(http.MethodGet, "/api/custom/ping?name=microbase", nil)
	rec := httptest.NewRecorder()
	ec.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"who":"microbase"`) {
		t.Fatalf("unexpected response body: %s", rec.Body.String())
	}
}

func TestPocketBaseCompatRouteAndHooks(t *testing.T) {
	eng := NewEngine(nil)
	err := eng.LoadScript("booking.pb.js", `
		routerAdd("POST", "/api/booking/reserve", (e) => {
			const data = new DynamicModel({ room_id: "", count: 0 });
			e.bindBody(data);
			if (!data.room_id) {
				throw new BadRequestError("room_id is required");
			}
			return e.json(201, {
				ok: true,
				room: data.room_id,
				user: e.auth ? e.auth.get("email") : "anon",
			});
		}, $apis.requireAuth("users"));

		onRecordAfterUpdateSuccess((e) => {
			const cur = e.record.get("status");
			const prev = e.record.original().get("status");
			if (cur === prev) {
				throw new Error("status unchanged");
			}
		}, "bookings");

		cronAdd("cleanup_job", "0 3 * * *", () => {
			console.log("cleanup");
		});
	`)
	if err != nil {
		t.Fatalf("LoadScript pb_compat failed: %v", err)
	}

	if len(eng.crons) != 1 || eng.crons[0].id != "cleanup_job" {
		t.Fatalf("expected 1 registered cron job, got %+v", eng.crons)
	}

	ec := echo.New()
	// Middleware that simulates authenticated user when X-Test-Auth header is present
	eng.RegisterRoutes(ec, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if email := c.Request().Header.Get("X-Test-Auth"); email != "" {
				collection := c.Request().Header.Get("X-Test-Collection")
				if collection == "" {
					collection = "users"
				}
				c.Set("auth_claims", map[string]any{"record_id": "u_123", "collection": collection, "email": email, "role": "user"})
			}
			return next(c)
		}
	})

	// 1. Unauthenticated request -> 401
	req1 := httptest.NewRequest(http.MethodPost, "/api/booking/reserve", strings.NewReader(`{"room_id":"A1"}`))
	rec1 := httptest.NewRecorder()
	ec.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when unauthenticated, got %d: %s", rec1.Code, rec1.Body.String())
	}
	wrong := httptest.NewRequest(http.MethodPost, "/api/booking/reserve", strings.NewReader(`{}`))
	wrong.Header.Set("X-Test-Auth", "alice@example.com")
	wrong.Header.Set("X-Test-Collection", "other")
	wrongRec := httptest.NewRecorder()
	ec.ServeHTTP(wrongRec, wrong)
	if wrongRec.Code != http.StatusForbidden {
		t.Fatalf("wrong collection accepted: %d", wrongRec.Code)
	}

	// 2. Authenticated but missing room_id -> 400 BadRequestError
	req2 := httptest.NewRequest(http.MethodPost, "/api/booking/reserve", strings.NewReader(`{}`))
	req2.Header.Set("X-Test-Auth", "alice@example.com")
	rec2 := httptest.NewRecorder()
	ec.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest || !strings.Contains(rec2.Body.String(), "room_id is required") {
		t.Fatalf("expected 400 BadRequestError, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// 3. Authenticated with valid body -> 201 JSON
	req3 := httptest.NewRequest(http.MethodPost, "/api/booking/reserve", strings.NewReader(`{"room_id":"A1","count":2}`))
	req3.Header.Set("X-Test-Auth", "alice@example.com")
	rec3 := httptest.NewRecorder()
	ec.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusCreated || !strings.Contains(rec3.Body.String(), `"user":"alice@example.com"`) {
		t.Fatalf("expected 201 with user email, got %d: %s", rec3.Code, rec3.Body.String())
	}

	// 4. PocketBase v0.23+ hook alias (fn, ...collections) + e.record.original()
	eng.RunAfter("afterUpdate", "bookings", map[string]any{
		"record":   map[string]any{"id": "b1", "status": "approved"},
		"original": map[string]any{"id": "b1", "status": "pending"},
	})
}
