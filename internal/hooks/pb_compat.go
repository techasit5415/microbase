package hooks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/labstack/echo/v4"
)

type pbCronJob struct {
	id         string
	expression string
	fn         goja.Callable
	file       string
}

var safeIdentRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func (e *Engine) registerPocketBaseCompat() {
	// PocketBase v0.23+ hook aliases: support BOTH (collection, fn) and (fn, ...collections)
	registerPBHook := func(event string) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				panic(e.vm.NewTypeError("hook requires a callback function"))
			}
			curFile := ""
			if fv := e.vm.Get("__currentHookFile"); fv != nil {
				curFile = fv.String()
			}
			// PocketBase v0.23+ signature: onRecordAfterUpdateSuccess((e) => {}, "col1", "col2")
			if fn, ok := goja.AssertFunction(call.Arguments[0]); ok {
				if len(call.Arguments) == 1 {
					e.hooks[event] = append(e.hooks[event], hookHandler{collection: "*", fn: fn, file: curFile})
				} else {
					for _, arg := range call.Arguments[1:] {
						e.hooks[event] = append(e.hooks[event], hookHandler{collection: arg.String(), fn: fn, file: curFile})
					}
				}
				return goja.Undefined()
			}
			// Legacy / Microbase signature: onRecordAfterUpdateSuccess("col", (e) => {})
			if len(call.Arguments) >= 2 {
				if fn, ok := goja.AssertFunction(call.Arguments[1]); ok {
					e.hooks[event] = append(e.hooks[event], hookHandler{collection: call.Arguments[0].String(), fn: fn, file: curFile})
					return goja.Undefined()
				}
			}
			panic(e.vm.NewTypeError("hook callback must be a function"))
		}
	}

	_ = e.vm.Set("onRecordCreate", registerPBHook("beforeCreate"))
	_ = e.vm.Set("onRecordUpdate", registerPBHook("beforeUpdate"))
	_ = e.vm.Set("onRecordDelete", registerPBHook("beforeDelete"))
	_ = e.vm.Set("onRecordAfterCreateSuccess", registerPBHook("afterCreate"))
	_ = e.vm.Set("onRecordAfterUpdateSuccess", registerPBHook("afterUpdate"))
	_ = e.vm.Set("onRecordAfterDeleteSuccess", registerPBHook("afterDelete"))

	// PocketBase HTTP Error constructors: BadRequestError, UnauthorizedError, ForbiddenError, NotFoundError
	registerErrCtor := func(name string, status int) {
		_ = e.vm.Set(name, func(call goja.ConstructorCall) *goja.Object {
			msg := http.StatusText(status)
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) {
				msg = call.Arguments[0].String()
			}
			obj := call.This
			_ = obj.Set("status", status)
			_ = obj.Set("message", msg)
			_ = obj.Set("name", name)
			return obj
		})
	}
	registerErrCtor("BadRequestError", http.StatusBadRequest)
	registerErrCtor("UnauthorizedError", http.StatusUnauthorized)
	registerErrCtor("ForbiddenError", http.StatusForbidden)
	registerErrCtor("NotFoundError", http.StatusNotFound)

	// new DynamicModel({ field: "" })
	_ = e.vm.Set("DynamicModel", func(call goja.ConstructorCall) *goja.Object {
		if len(call.Arguments) > 0 {
			if obj, ok := call.Arguments[0].(*goja.Object); ok {
				return obj
			}
		}
		return call.This
	})

	// new Record(collection)
	_ = e.vm.Set("Record", func(call goja.ConstructorCall) *goja.Object {
		colName := ""
		if len(call.Arguments) > 0 {
			switch v := call.Arguments[0].Export().(type) {
			case string:
				colName = v
			case map[string]any:
				if n, ok := v["name"].(string); ok {
					colName = n
				}
			}
		}
		return e.wrapPBRecord(colName, map[string]any{})
	})

	// $apis.requireAuth(collection?) & $apis.requireSuperuserAuth()
	apisObj := e.vm.NewObject()
	_ = apisObj.Set("requireAuth", func(call goja.FunctionCall) goja.Value {
		col := ""
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) {
			col = call.Arguments[0].String()
		}
		return e.vm.ToValue(map[string]any{"__pbMiddleware": "requireAuth", "collection": col})
	})
	_ = apisObj.Set("requireSuperuserAuth", func(call goja.FunctionCall) goja.Value {
		return e.vm.ToValue(map[string]any{"__pbMiddleware": "requireSuperuserAuth"})
	})
	_ = e.vm.Set("$apis", apisObj)

	// cronAdd(id, expr, handler)
	_ = e.vm.Set("cronAdd", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 3 {
			panic(e.vm.NewTypeError("cronAdd requires (id, expr, handler)"))
		}
		id := call.Arguments[0].String()
		expr := call.Arguments[1].String()
		fn, ok := goja.AssertFunction(call.Arguments[2])
		if !ok {
			panic(e.vm.NewTypeError("cronAdd handler must be a function"))
		}
		curFile := ""
		if fv := e.vm.Get("__currentHookFile"); fv != nil {
			curFile = fv.String()
		}
		e.crons = append(e.crons, pbCronJob{id: id, expression: expr, fn: fn, file: curFile})
		slog.Info("js hook cron registered", "id", id, "expression", expr, "file", curFile)
		return goja.Undefined()
	})
}

func (e *Engine) newPBAppObject() *goja.Object {
	appObj := e.vm.NewObject()

	_ = appObj.Set("findCollectionByNameOrId", func(name string) *goja.Object {
		o := e.vm.NewObject()
		_ = o.Set("id", name)
		_ = o.Set("name", name)
		return o
	})

	_ = appObj.Set("findFirstRecordByFilter", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 2 {
			panic(e.newPBError(http.StatusNotFound, "record not found"))
		}
		col := call.Arguments[0].String()
		filter := call.Arguments[1].String()
		var params map[string]any
		if len(call.Arguments) >= 3 {
			if m, ok := call.Arguments[2].Export().(map[string]any); ok {
				params = m
			}
		}
		recs, err := e.queryPBRecords(col, filter, "", 1, 0, params)
		if err != nil || len(recs) == 0 {
			panic(e.newPBError(http.StatusNotFound, "record not found"))
		}
		return e.wrapPBRecord(col, recs[0])
	})

	_ = appObj.Set("findRecordsByFilter", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 2 {
			return e.vm.ToValue([]any{})
		}
		col := call.Arguments[0].String()
		filter := call.Arguments[1].String()
		sortStr := ""
		limit := 50
		offset := 0
		var params map[string]any
		if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) {
			sortStr = call.Arguments[2].String()
		}
		if len(call.Arguments) >= 4 && !goja.IsUndefined(call.Arguments[3]) {
			limit = int(call.Arguments[3].ToInteger())
		}
		if len(call.Arguments) >= 5 && !goja.IsUndefined(call.Arguments[4]) {
			offset = int(call.Arguments[4].ToInteger())
		}
		if len(call.Arguments) >= 6 {
			if m, ok := call.Arguments[5].Export().(map[string]any); ok {
				params = m
			}
		}
		recs, err := e.queryPBRecords(col, filter, sortStr, limit, offset, params)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		out := make([]*goja.Object, 0, len(recs))
		for _, r := range recs {
			out = append(out, e.wrapPBRecord(col, r))
		}
		return e.vm.ToValue(out)
	})

	_ = appObj.Set("save", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 1 {
			return goja.Undefined()
		}
		recObj, ok := call.Arguments[0].(*goja.Object)
		if !ok {
			panic(e.vm.NewTypeError("app.save requires a Record"))
		}
		col := recObj.Get("__collection").String()
		data, ok := recObj.Get("__data").Export().(map[string]any)
		if !ok || !safeIdentRe.MatchString(col) {
			panic(e.newPBError(http.StatusBadRequest, "invalid record or collection"))
		}
		if err := e.savePBRecord(col, data); err != nil {
			panic(e.vm.NewGoError(err))
		}
		_ = recObj.Set("id", data["id"])
		return goja.Undefined()
	})

	_ = appObj.Set("delete", func(call goja.FunctionCall) goja.Value {
		if e.pool == nil || len(call.Arguments) < 1 {
			return goja.Undefined()
		}
		recObj, ok := call.Arguments[0].(*goja.Object)
		if !ok {
			return goja.Undefined()
		}
		col := recObj.Get("__collection").String()
		id := fmt.Sprint(recObj.Get("id").Export())
		if !safeIdentRe.MatchString(col) || id == "" {
			return goja.Undefined()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, err := e.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM "%s" WHERE id::text = $1`, col), id)
		if err != nil {
			panic(e.vm.NewGoError(err))
		}
		return goja.Undefined()
	})

	return appObj
}

func (e *Engine) newPBError(status int, msg string) *goja.Object {
	obj := e.vm.NewObject()
	_ = obj.Set("status", status)
	_ = obj.Set("message", msg)
	return obj
}

func (e *Engine) wrapPBRecord(collection string, data map[string]any, orig ...map[string]any) *goja.Object {
	if data == nil {
		data = map[string]any{}
	}
	obj := e.vm.NewObject()
	_ = obj.Set("__collection", collection)
	_ = obj.Set("__data", data)
	if id, ok := data["id"]; ok {
		_ = obj.Set("id", id)
	}
	_ = obj.Set("collection", func() *goja.Object {
		c := e.vm.NewObject()
		_ = c.Set("name", collection)
		_ = c.Set("id", collection)
		return c
	})
	_ = obj.Set("get", func(k string) any { return data[k] })
	_ = obj.Set("getString", func(k string) string {
		if v, ok := data[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	})
	_ = obj.Set("getBool", func(k string) bool {
		if v, ok := data[k].(bool); ok {
			return v
		}
		return false
	})
	_ = obj.Set("getInt", func(k string) int64 {
		switch v := data[k].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		case float64:
			return int64(v)
		case string:
			n, _ := strconv.ParseInt(v, 10, 64)
			return n
		}
		return 0
	})
	_ = obj.Set("getStringSlice", func(k string) []string {
		switch v := data[k].(type) {
		case []string:
			return v
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if item != nil {
					out = append(out, fmt.Sprint(item))
				}
			}
			return out
		case string:
			if v != "" {
				return []string{v}
			}
		}
		return []string{}
	})
	_ = obj.Set("set", func(k string, v any) {
		data[k] = v
		if k == "id" {
			_ = obj.Set("id", v)
		}
	})
	_ = obj.Set("original", func() *goja.Object {
		if len(orig) > 0 && orig[0] != nil {
			return e.wrapPBRecord(collection, orig[0])
		}
		return obj
	})
	return obj
}

var pbParamRe = regexp.MustCompile(`\{:([a-zA-Z0-9_]+)\}`)

func sanitizePBHookFilter(filter string, params map[string]any) (string, []any, error) {
	trimmed := strings.TrimSpace(filter)
	if trimmed == "" {
		return "", nil, nil
	}
	// Reject stacked statements, SQL comments, and system-table probing inside JS hook filter expressions.
	var out strings.Builder
	args := make([]any, 0)
	inSingle := false
	inDouble := false
	n := len(trimmed)
	for i := 0; i < n; i++ {
		ch := trimmed[i]
		if inSingle {
			if ch == '\\' && i+1 < n {
				out.WriteByte(ch)
				out.WriteByte(trimmed[i+1])
				i++
				continue
			}
			if ch == '\'' {
				if i+1 < n && trimmed[i+1] == '\'' {
					out.WriteByte(ch)
					out.WriteByte(trimmed[i+1])
					i++
					continue
				}
				inSingle = false
			}
			out.WriteByte(ch)
			continue
		}
		if inDouble {
			if ch == '\\' && i+1 < n {
				out.WriteByte(ch)
				out.WriteByte(trimmed[i+1])
				i++
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			out.WriteByte(ch)
			continue
		}
		switch {
		case ch == '\'':
			inSingle = true
			out.WriteByte(ch)
		case ch == '"':
			inDouble = true
			out.WriteByte(ch)
		case ch == ';':
			return "", nil, fmt.Errorf("semicolons are not allowed in hook filter expression")
		case ch == '-' && i+1 < n && trimmed[i+1] == '-':
			return "", nil, fmt.Errorf("SQL comments are not allowed in hook filter expression")
		case ch == '/' && i+1 < n && trimmed[i+1] == '*':
			return "", nil, fmt.Errorf("SQL block comments are not allowed in hook filter expression")
		case ch == '&' && i+1 < n && trimmed[i+1] == '&':
			out.WriteString(" AND ")
			i++
		case ch == '|' && i+1 < n && trimmed[i+1] == '|':
			out.WriteString(" OR ")
			i++
		case ch == '=' && i+1 < n && trimmed[i+1] == '=':
			out.WriteByte('=')
			i++
		case ch == '{' && i+2 < n && trimmed[i+1] == ':':
			end := strings.IndexByte(trimmed[i:], '}')
			if end == -1 {
				return "", nil, fmt.Errorf("unterminated parameter placeholder in hook filter")
			}
			key := trimmed[i+2 : i+end]
			if !safeIdentRe.MatchString(key) {
				return "", nil, fmt.Errorf("invalid parameter placeholder %q in hook filter", key)
			}
			args = append(args, params[key])
			out.WriteString(fmt.Sprintf("$%d", len(args)))
			i += end
		default:
			out.WriteByte(ch)
		}
	}
	if inSingle || inDouble {
		return "", nil, fmt.Errorf("unterminated string literal in hook filter")
	}
	upper := strings.ToUpper(out.String())
	for _, banned := range []string{" UNION ", " pg_", "_SUPERUSERS", "_SETTINGS", "_OAUTH_"} {
		if strings.Contains(" "+upper+" ", strings.ToUpper(banned)) {
			return "", nil, fmt.Errorf("forbidden SQL token in hook filter expression")
		}
	}
	return " WHERE " + out.String(), args, nil
}

func (e *Engine) queryPBRecords(col, filter, sortStr string, limit, offset int, params map[string]any) ([]map[string]any, error) {
	if !safeIdentRe.MatchString(col) || strings.HasPrefix(col, "_") {
		return nil, fmt.Errorf("invalid collection name %q", col)
	}
	where, args, err := sanitizePBHookFilter(filter, params)
	if err != nil {
		return nil, err
	}
	orderBy := ""
	if s := strings.TrimSpace(sortStr); s != "" {
		desc := strings.HasPrefix(s, "-")
		field := strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
		if safeIdentRe.MatchString(field) {
			if desc {
				orderBy = fmt.Sprintf(` ORDER BY "%s" DESC`, field)
			} else {
				orderBy = fmt.Sprintf(` ORDER BY "%s" ASC`, field)
			}
		}
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	query := fmt.Sprintf(`SELECT * FROM "%s"%s%s LIMIT %d OFFSET %d`, col, where, orderBy, limit, offset)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	rows, err := e.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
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
	return out, rows.Err()
}

func (e *Engine) savePBRecord(col string, data map[string]any) error {
	if _, hasID := data["id"]; !hasID || fmt.Sprint(data["id"]) == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		data["id"] = hex.EncodeToString(b)[:15]
	}
	cols := make([]string, 0, len(data))
	placeholders := make([]string, 0, len(data))
	updates := make([]string, 0, len(data))
	args := make([]any, 0, len(data))
	i := 1
	for k, v := range data {
		if !safeIdentRe.MatchString(k) {
			continue
		}
		cols = append(cols, fmt.Sprintf(`"%s"`, k))
		placeholders = append(placeholders, fmt.Sprintf("$%d", i))
		if k != "id" {
			updates = append(updates, fmt.Sprintf(`"%s" = EXCLUDED."%s"`, k, k))
		}
		args = append(args, v)
		i++
	}
	if len(cols) == 0 {
		return fmt.Errorf("empty record")
	}
	sqlStr := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s) ON CONFLICT (id) DO UPDATE SET %s`,
		col, strings.Join(cols, ", "), strings.Join(placeholders, ", "), strings.Join(updates, ", "))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := e.pool.Exec(ctx, sqlStr, args...)
	return err
}

func (e *Engine) extractPBAuthObject(c echo.Context) goja.Value {
	rawClaims := c.Get("auth_claims")
	if rawClaims == nil {
		return goja.Null()
	}
	uid, email, role, collection, isSuper := decodeHookAuthClaims(rawClaims)
	if uid == "" && email == "" && role == "" {
		return goja.Null()
	}
	if isSuper && collection == "" {
		collection = "_superusers"
	}
	data := map[string]any{
		"id":           uid,
		"email":        email,
		"role":         role,
		"is_superuser": isSuper,
	}
	return e.wrapPBRecord(collection, data)
}
