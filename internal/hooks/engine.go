package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/techasit5415/microbase/internal/models"
)

const hookTimeout = 5 * time.Second

type hookHandler struct {
	collection string
	fn         goja.Callable
	file       string
}

type customRoute struct {
	method           string
	path             string
	fn               goja.Callable
	file             string
	requireAuth      bool
	authCollection   string
	requireSuperuser bool
}

// Engine manages embedded JavaScript hooks (mb_hooks/*.js or pb_hooks/*.js) using Goja.
type Engine struct {
	mu     sync.Mutex
	vm     *goja.Runtime
	pool   *pgxpool.Pool
	hooks  map[string][]hookHandler // event -> handlers
	routes []customRoute
	crons  []pbCronJob
	files  []string
}

// NewEngine creates a new JS hooks engine bound to the optional PostgreSQL pool.
func NewEngine(pool *pgxpool.Pool) *Engine {
	vm := goja.New()
	eng := &Engine{
		vm:    vm,
		pool:  pool,
		hooks: make(map[string][]hookHandler),
	}
	eng.registerGlobals()
	return eng
}

// LoadDir loads and executes all *.js files in dir in sorted order.
// Missing directories are ignored cleanly.
func (e *Engine) LoadDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read hooks dir %s: %w", dir, err)
	}
	var jsFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".js") {
			jsFiles = append(jsFiles, entry.Name())
		}
	}
	sort.Strings(jsFiles)

	for _, name := range jsFiles {
		full := filepath.Join(dir, name)
		src, err := os.ReadFile(full)
		if err != nil {
			return fmt.Errorf("read hook %s: %w", name, err)
		}
		if err := e.LoadScript(name, string(src)); err != nil {
			return err
		}
	}
	if len(jsFiles) > 0 {
		slog.Info("js hooks loaded", "dir", dir, "files", len(jsFiles), "routes", len(e.routes))
	}
	return nil
}

// LoadScript compiles and runs a JS hook script inside the engine.
func (e *Engine) LoadScript(name, src string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.vm.Set("__currentHookFile", name)
	timer := time.AfterFunc(hookTimeout, func() {
		e.vm.Interrupt("hook initialization timed out")
	})
	defer timer.Stop()
	defer e.vm.ClearInterrupt()

	if _, err := e.vm.RunScript(name, src); err != nil {
		return fmt.Errorf("hook %s failed: %w", name, err)
	}
	e.files = append(e.files, name)
	return nil
}

// RegisterRoutes mounts any custom routes declared via routerAdd(method, path, handler, ...middlewares) onto Echo.
func (e *Engine) RegisterRoutes(ec *echo.Echo, mws ...echo.MiddlewareFunc) {
	e.mu.Lock()
	routesCopy := append([]customRoute(nil), e.routes...)
	e.mu.Unlock()

	for _, r := range routesCopy {
		route := r
		handler := func(c echo.Context) error {
			return e.invokeRoute(route, c)
		}
		switch strings.ToUpper(route.method) {
		case http.MethodGet:
			ec.GET(route.path, handler, mws...)
		case http.MethodPost:
			ec.POST(route.path, handler, mws...)
		case http.MethodPut:
			ec.PUT(route.path, handler, mws...)
		case http.MethodPatch:
			ec.PATCH(route.path, handler, mws...)
		case http.MethodDelete:
			ec.DELETE(route.path, handler, mws...)
		default:
			ec.Any(route.path, handler, mws...)
		}
		slog.Info("js hook route mounted", "method", route.method, "path", route.path, "file", route.file)
	}
}

func decodeHookAuthClaims(rawClaims any) (id, email, role, collection string, isSuperuser bool) {
	if rawClaims == nil {
		return "", "", "", "", false
	}
	var cm map[string]any
	if m, ok := rawClaims.(map[string]any); ok {
		cm = m
	} else if b, err := json.Marshal(rawClaims); err == nil {
		_ = json.Unmarshal(b, &cm)
	}
	if len(cm) == 0 {
		return "", "", "", "", false
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := cm[k]; ok && v != nil {
				s := strings.TrimSpace(fmt.Sprint(v))
				if s != "" && s != "<nil>" {
					return s
				}
			}
		}
		return ""
	}
	id = strField("record_id", "RecordID", "user_id", "UserID", "id", "ID")
	email = strField("email", "Email")
	role = strField("role", "Role")
	collection = strField("collection", "Collection")
	if b, ok := cm["is_superuser"].(bool); ok && b {
		isSuperuser = true
	}
	if b, ok := cm["IsSuperuser"].(bool); ok && b {
		isSuperuser = true
	}
	if strings.EqualFold(role, "superuser") {
		isSuperuser = true
	}
	return id, email, role, collection, isSuperuser
}

func newHookSafeHTTPClient(timeout time.Duration) *http.Client {
	allowPriv := func() bool {
		v := strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_PRIVATE_WEBHOOKS")))
		return v == "1" || v == "true" || v == "yes"
	}
	isBlocked := func(ip net.IP) bool {
		return ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 15 * time.Second}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if allowPriv() {
					return dialer.DialContext(ctx, network, addr)
				}
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("invalid target address: %w", err)
				}
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil || len(ips) == 0 {
					return nil, fmt.Errorf("failed to resolve host %q", host)
				}
				for _, ipAddr := range ips {
					if isBlocked(ipAddr.IP) {
						return nil, fmt.Errorf("outbound request to private/internal IP %s is blocked", ipAddr.IP.String())
					}
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
			},
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (e *Engine) invokeRoute(route customRoute, c echo.Context) error {
	if route.requireAuth || route.requireSuperuser {
		rawClaims := c.Get("auth_claims")
		if rawClaims == nil {
			return c.JSON(http.StatusUnauthorized, map[string]any{
				"status":  http.StatusUnauthorized,
				"code":    "UNAUTHORIZED",
				"message": "The request requires valid record authorization token.",
				"data":    map[string]any{},
			})
		}
		_, _, _, claimCol, isSuper := decodeHookAuthClaims(rawClaims)
		if route.requireSuperuser && !isSuper {
			return c.JSON(http.StatusForbidden, map[string]any{
				"status":  http.StatusForbidden,
				"code":    "FORBIDDEN",
				"message": "Only superusers can perform this action.",
				"data":    map[string]any{},
			})
		}
		if route.authCollection != "" && !isSuper && claimCol != route.authCollection {
			return c.JSON(http.StatusForbidden, map[string]any{
				"status":  http.StatusForbidden,
				"code":    "FORBIDDEN",
				"message": fmt.Sprintf("The request requires valid %q record authorization token.", route.authCollection),
				"data":    map[string]any{},
			})
		}
	}

	var bodyMap map[string]any
	if c.Request().Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(c.Request().Body, 2<<20))
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &bodyMap)
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	timer := time.AfterFunc(hookTimeout, func() {
		e.vm.Interrupt("route handler timed out")
	})
	defer timer.Stop()
	defer e.vm.ClearInterrupt()

	statusCode := http.StatusOK
	responded := false
	var responseJSON any
	var responseText string
	isTextResponse := false

	ctxObj := e.vm.NewObject()
	_ = ctxObj.Set("method", c.Request().Method)
	_ = ctxObj.Set("path", c.Request().URL.Path)
	_ = ctxObj.Set("body", bodyMap)
	_ = ctxObj.Set("param", func(name string) string { return c.Param(name) })
	_ = ctxObj.Set("query", func(name string) string { return c.QueryParam(name) })
	_ = ctxObj.Set("header", func(name string) string { return c.Request().Header.Get(name) })
	_ = ctxObj.Set("status", func(code int) { statusCode = code })

	// PocketBase v0.23+ route event compatibility: e.bindBody, e.json, e.string, e.auth, e.app, e.next
	_ = ctxObj.Set("bindBody", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 || bodyMap == nil {
			return goja.Undefined()
		}
		target := call.Arguments[0].ToObject(e.vm)
		if target == nil {
			return goja.Undefined()
		}
		for k, v := range bodyMap {
			_ = target.Set(k, v)
		}
		return goja.Undefined()
	})
	_ = ctxObj.Set("json", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) >= 1 {
			statusCode = int(call.Arguments[0].ToInteger())
		}
		if len(call.Arguments) >= 2 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
			responseJSON = call.Arguments[1].Export()
		}
		responded = true
		isTextResponse = false
		return goja.Undefined()
	})
	_ = ctxObj.Set("string", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) >= 1 {
			statusCode = int(call.Arguments[0].ToInteger())
		}
		if len(call.Arguments) >= 2 && call.Arguments[1] != nil {
			responseText = call.Arguments[1].String()
		}
		responded = true
		isTextResponse = true
		return goja.Undefined()
	})
	_ = ctxObj.Set("auth", e.extractPBAuthObject(c))
	_ = ctxObj.Set("app", e.newPBAppObject())
	_ = ctxObj.Set("next", func() any { return nil })

	val, err := route.fn(goja.Undefined(), ctxObj)
	if err != nil {
		if ex, ok := err.(*goja.Exception); ok {
			if exported, ok := ex.Value().Export().(map[string]any); ok {
				if st, ok := exported["status"]; ok {
					var code int
					switch sv := st.(type) {
					case int64:
						code = int(sv)
					case float64:
						code = int(sv)
					case int:
						code = sv
					}
					if code >= 400 && code < 600 {
						msg := fmt.Sprint(exported["message"])
						return c.JSON(code, map[string]any{
							"status":  code,
							"code":    strings.ToUpper(strings.ReplaceAll(http.StatusText(code), " ", "_")),
							"message": msg,
							"data":    map[string]any{},
						})
					}
				}
			}
		}
		slog.Error("js route error", "path", route.path, "file", route.file, "error", err)
		return c.JSON(http.StatusInternalServerError, map[string]any{
			"status":  http.StatusInternalServerError,
			"code":    "INTERNAL_ERROR",
			"message": err.Error(),
			"data":    map[string]any{},
		})
	}
	if responded {
		if isTextResponse {
			return c.String(statusCode, responseText)
		}
		return c.JSON(statusCode, responseJSON)
	}
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return c.NoContent(statusCode)
	}
	return c.JSON(statusCode, val.Export())
}

// RunBefore executes before-lifecycle hooks (e.g. "beforeCreate", "beforeUpdate", "beforeDelete").
// Hooks may mutate payload["data"] in place or throw an Error to abort the operation.
func (e *Engine) RunBefore(event, collection string, payload map[string]any) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	handlers := e.matchingHandlers(event, collection)
	if len(handlers) == 0 {
		return nil
	}

	for _, h := range handlers {
		timer := time.AfterFunc(hookTimeout, func() {
			e.vm.Interrupt("hook execution timed out")
		})
		evObj := e.buildLifecycleEvent(collection, payload)
		_, err := h.fn(goja.Undefined(), evObj)
		timer.Stop()
		e.vm.ClearInterrupt()
		if err != nil {
			if ex, ok := err.(*goja.Exception); ok {
				if exported, ok := ex.Value().Export().(map[string]any); ok {
					if msg, ok := exported["message"]; ok {
						return fmt.Errorf("%v", msg)
					}
				}
				return fmt.Errorf("%s", strings.TrimPrefix(ex.Value().String(), "Error: "))
			}
			return err
		}
		// Copy back any mutated fields in payload["data"]
		if dataVal := evObj.Get("data"); dataVal != nil && !goja.IsUndefined(dataVal) {
			if newData, ok := dataVal.Export().(map[string]any); ok {
				if origData, ok := payload["data"].(map[string]any); ok {
					for k, v := range newData {
						origData[k] = v
					}
				}
			}
		}
	}
	return nil
}

// RunAfter executes after-lifecycle hooks asynchronously/safely (errors are logged, never fail the request).
func (e *Engine) RunAfter(event, collection string, payload map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()

	handlers := e.matchingHandlers(event, collection)
	if len(handlers) == 0 {
		return
	}

	for _, h := range handlers {
		timer := time.AfterFunc(hookTimeout, func() {
			e.vm.Interrupt("after-hook timed out")
		})
		evObj := e.buildLifecycleEvent(collection, payload)
		_, err := h.fn(goja.Undefined(), evObj)
		timer.Stop()
		e.vm.ClearInterrupt()
		if err != nil {
			slog.Warn("js after-hook error", "event", event, "collection", collection, "file", h.file, "error", err)
		}
	}
}

func (e *Engine) buildLifecycleEvent(collection string, payload map[string]any) *goja.Object {
	evObj := e.vm.NewObject()
	for k, v := range payload {
		_ = evObj.Set(k, v)
	}
	_ = evObj.Set("app", e.newPBAppObject())
	_ = evObj.Set("next", func() any { return nil })
	if rec, ok := payload["record"].(map[string]any); ok {
		orig, _ := payload["original"].(map[string]any)
		_ = evObj.Set("record", e.wrapPBRecord(collection, rec, orig))
	} else if data, ok := payload["data"].(map[string]any); ok {
		orig, _ := payload["original"].(map[string]any)
		_ = evObj.Set("record", e.wrapPBRecord(collection, data, orig))
	}
	return evObj
}

func (e *Engine) matchingHandlers(event, collection string) []hookHandler {
	list := e.hooks[event]
	if len(list) == 0 {
		return nil
	}
	var out []hookHandler
	for _, h := range list {
		if h.collection == "*" || h.collection == "" || h.collection == collection {
			out = append(out, h)
		}
	}
	return out
}

func (e *Engine) registerGlobals() {
	registerHook := func(event string) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			var col string
			var fnVal goja.Value
			if len(call.Arguments) == 1 {
				col = "*"
				fnVal = call.Arguments[0]
			} else if len(call.Arguments) >= 2 {
				col = call.Arguments[0].String()
				fnVal = call.Arguments[1]
			} else {
				panic(e.vm.NewTypeError("hook requires (collection, fn) or (fn)"))
			}
			fn, ok := goja.AssertFunction(fnVal)
			if !ok {
				panic(e.vm.NewTypeError("hook callback must be a function"))
			}
			curFile := ""
			if fv := e.vm.Get("__currentHookFile"); fv != nil {
				curFile = fv.String()
			}
			e.hooks[event] = append(e.hooks[event], hookHandler{collection: col, fn: fn, file: curFile})
			return goja.Undefined()
		}
	}

	_ = e.vm.Set("onRecordBeforeCreate", registerHook("beforeCreate"))
	_ = e.vm.Set("onRecordAfterCreate", registerHook("afterCreate"))
	_ = e.vm.Set("onRecordBeforeUpdate", registerHook("beforeUpdate"))
	_ = e.vm.Set("onRecordAfterUpdate", registerHook("afterUpdate"))
	_ = e.vm.Set("onRecordBeforeDelete", registerHook("beforeDelete"))
	_ = e.vm.Set("onRecordAfterDelete", registerHook("afterDelete"))

	_ = e.vm.Set("routerAdd", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 3 {
			panic(e.vm.NewTypeError("routerAdd requires (method, path, handler, ...middlewares)"))
		}
		method := strings.ToUpper(call.Arguments[0].String())
		path := call.Arguments[1].String()
		fn, ok := goja.AssertFunction(call.Arguments[2])
		if !ok {
			panic(e.vm.NewTypeError("routerAdd handler must be a function"))
		}
		curFile := ""
		if fv := e.vm.Get("__currentHookFile"); fv != nil {
			curFile = fv.String()
		}
		cr := customRoute{method: method, path: path, fn: fn, file: curFile}
		for _, mwArg := range call.Arguments[3:] {
			if mwObj := mwArg.ToObject(e.vm); mwObj != nil {
				if kind := mwObj.Get("__pbMiddleware"); kind != nil && !goja.IsUndefined(kind) {
					switch kind.String() {
					case "requireAuth":
						cr.requireAuth = true
						if colVal := mwObj.Get("collection"); colVal != nil && !goja.IsUndefined(colVal) && !goja.IsNull(colVal) {
							cr.authCollection = strings.TrimSpace(colVal.String())
						}
					case "requireSuperuserAuth":
						cr.requireAuth = true
						cr.requireSuperuser = true
					}
				}
			}
		}
		e.routes = append(e.routes, cr)
		return goja.Undefined()
	})

	// console.log / warn / error
	consoleObj := e.vm.NewObject()
	formatArgs := func(args []goja.Value) string {
		parts := make([]string, len(args))
		for i, a := range args {
			parts[i] = a.String()
		}
		return strings.Join(parts, " ")
	}
	_ = consoleObj.Set("log", func(call goja.FunctionCall) goja.Value {
		slog.Info("[hook] " + formatArgs(call.Arguments))
		return goja.Undefined()
	})
	_ = consoleObj.Set("warn", func(call goja.FunctionCall) goja.Value {
		slog.Warn("[hook] " + formatArgs(call.Arguments))
		return goja.Undefined()
	})
	_ = consoleObj.Set("error", func(call goja.FunctionCall) goja.Value {
		slog.Error("[hook] " + formatArgs(call.Arguments))
		return goja.Undefined()
	})
	_ = e.vm.Set("console", consoleObj)

	// $http.send({ url, method, headers, body, timeout })
	httpObj := e.vm.NewObject()
	_ = httpObj.Set("send", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(e.vm.NewTypeError("$http.send requires an options object"))
		}
		opts, ok := call.Arguments[0].Export().(map[string]any)
		if !ok {
			panic(e.vm.NewTypeError("$http.send options must be an object"))
		}
		rawURL := fmt.Sprint(opts["url"])
		method := "GET"
		if m, ok := opts["method"].(string); ok && m != "" {
			method = strings.ToUpper(m)
		}
		var bodyReader io.Reader
		if b, exists := opts["body"]; exists && b != nil {
			switch bv := b.(type) {
			case string:
				bodyReader = strings.NewReader(bv)
			default:
				jb, _ := json.Marshal(bv)
				bodyReader = bytes.NewReader(jb)
			}
		}
		req, err := http.NewRequest(method, rawURL, bodyReader)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		if hdrs, ok := opts["headers"].(map[string]any); ok {
			for k, v := range hdrs {
				req.Header.Set(k, fmt.Sprint(v))
			}
		}
		resp, err := newHookSafeHTTPClient(4 * time.Second).Do(req)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		var jsonBody any
		_ = json.Unmarshal(respBody, &jsonBody)
		return e.vm.ToValue(map[string]any{
			"statusCode": resp.StatusCode,
			"raw":        string(respBody),
			"json":       jsonBody,
		})
	})
	_ = e.vm.Set("$http", httpObj)

	// $db.query(sql, ...args) & $db.exec(sql, ...args)
	dbObj := e.vm.NewObject()
	_ = dbObj.Set("query", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 1 {
			return e.vm.ToValue([]any{})
		}
		sqlStr := call.Arguments[0].String()
		args := make([]any, 0, len(call.Arguments)-1)
		for _, a := range call.Arguments[1:] {
			args = append(args, a.Export())
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		rows, err := e.pool.Query(ctx, sqlStr, args...)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		defer rows.Close()
		fds := rows.FieldDescriptions()
		var out []map[string]any
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				continue
			}
			row := make(map[string]any, len(fds))
			for i, fd := range fds {
				row[string(fd.Name)] = vals[i]
			}
			out = append(out, row)
		}
		return e.vm.ToValue(out)
	})
	_ = dbObj.Set("exec", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 1 {
			return e.vm.ToValue(0)
		}
		sqlStr := call.Arguments[0].String()
		args := make([]any, 0, len(call.Arguments)-1)
		for _, a := range call.Arguments[1:] {
			args = append(args, a.Export())
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		tag, err := e.pool.Exec(ctx, sqlStr, args...)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		return e.vm.ToValue(tag.RowsAffected())
	})
	_ = dbObj.Set("atomicAdjust", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 4 {
			panic(e.vm.NewTypeError("$db.atomicAdjust requires (collection, id, field, delta, opts?)"))
		}
		col := strings.TrimSpace(call.Arguments[0].String())
		id := call.Arguments[1].Export()
		field := strings.TrimSpace(call.Arguments[2].String())
		delta := call.Arguments[3].ToFloat()
		if !models.IsValidIdentifier(col) || !models.IsValidIdentifier(field) {
			panic(e.vm.NewTypeError("invalid collection or field identifier"))
		}

		args := []any{delta, id}
		newExpr := fmt.Sprintf(`(COALESCE("%s", 0) + $1)`, field)
		where := []string{`"id"::text = $2::text`}
		idx := 3
		if len(call.Arguments) >= 5 && !goja.IsUndefined(call.Arguments[4]) && !goja.IsNull(call.Arguments[4]) {
			if opts, ok := call.Arguments[4].Export().(map[string]any); ok {
				if mf, ok := opts["maxField"].(string); ok && mf != "" {
					if !models.IsValidIdentifier(mf) {
						panic(e.vm.NewTypeError("invalid maxField identifier"))
					}
					where = append(where, fmt.Sprintf(`%s <= "%s"`, newExpr, mf))
				}
				if mf, ok := opts["minField"].(string); ok && mf != "" {
					if !models.IsValidIdentifier(mf) {
						panic(e.vm.NewTypeError("invalid minField identifier"))
					}
					where = append(where, fmt.Sprintf(`%s >= "%s"`, newExpr, mf))
				}
				if mv, ok := opts["maxValue"]; ok && mv != nil {
					where = append(where, fmt.Sprintf(`%s <= $%d`, newExpr, idx))
					args = append(args, mv)
					idx++
				}
				if mv, ok := opts["minValue"]; ok && mv != nil {
					where = append(where, fmt.Sprintf(`%s >= $%d`, newExpr, idx))
					args = append(args, mv)
					idx++
				}
			}
		}

		sqlStr := fmt.Sprintf(`UPDATE "%s" SET "%s" = %s, "updated_at" = NOW() WHERE %s RETURNING *`, col, field, newExpr, strings.Join(where, " AND "))
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		rows, err := e.pool.Query(ctx, sqlStr, args...)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		defer rows.Close()
		if !rows.Next() {
			return goja.Null()
		}
		fds := rows.FieldDescriptions()
		vals, err := rows.Values()
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		row := make(map[string]any, len(fds))
		for i, fd := range fds {
			row[string(fd.Name)] = vals[i]
		}
		return e.vm.ToValue(row)
	})
	_ = e.vm.Set("$db", dbObj)

	// Register PocketBase v0.23+ compatibility globals ($apis, DynamicModel, Record, errors, cronAdd, PB hook aliases).
	e.registerPocketBaseCompat()
}
