package security_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestSupabaseRPC_AllowlistAndAccessRules(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Create auth collection + regular user
	rec, _ := doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name":"rpc_users","type":"auth","fields":[],
		"api_rules":{"create":"public","list":"auth","view":"auth","update":"locked","delete":"locked"}
	}`, adminTok)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create rpc_users failed: %d %s", rec.Code, rec.Body.String())
	}
	rec, userOut := doJSON(t, e, http.MethodPost, "/api/collections/rpc_users/register", `{"email":"u@rpc.local","password":"StrongPassword123!"}`, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register user failed: %d %s", rec.Code, rec.Body.String())
	}
	userTok, _ := userOut["token"].(string)

	// Create a safe Postgres function accepting jsonb payload
	rec, _ = doJSON(t, e, http.MethodPost, "/api/sql", `{"query":"CREATE OR REPLACE FUNCTION public.mb_add_nums(payload jsonb) RETURNS int AS $$ SELECT (payload->>'a')::int + (payload->>'b')::int $$ LANGUAGE sql;"}`, adminTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("create sql fn failed: %d %s", rec.Code, rec.Body.String())
	}

	// 1. Calling non-allowlisted function must fail
	rec, _ = doJSON(t, e, http.MethodPost, "/api/rpc/mb_add_nums", `{"a":2,"b":3}`, adminTok)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
		t.Fatalf("expected 404/403 for non-allowlisted RPC, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Calling system pg_* function must always be rejected
	rec, _ = doJSON(t, e, http.MethodPost, "/api/rpc/pg_read_file", `{}`, adminTok)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected system pg_* RPC blocked, got 200")
	}

	// 3. Register allowlisted RPC as locked
	rec, _ = doJSON(t, e, http.MethodPost, "/api/rpc", `{"name":"mb_add_nums","schema_name":"public","access_rule":"locked"}`, adminTok)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("upsert rpc failed: %d %s", rec.Code, rec.Body.String())
	}

	// Anon and regular user denied on locked RPC
	if r, _ := doJSON(t, e, http.MethodPost, "/api/rpc/mb_add_nums", `{"a":2,"b":3}`, ""); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for anon on locked RPC, got %d", r.Code)
	}
	if r, _ := doJSON(t, e, http.MethodPost, "/api/rpc/mb_add_nums", `{"a":2,"b":3}`, userTok); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for user on locked RPC, got %d", r.Code)
	}
	// Superuser allowed
	if r, _ := doJSON(t, e, http.MethodPost, "/api/rpc/mb_add_nums", `{"a":2,"b":3}`, adminTok); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for superuser on locked RPC, got %d %s", r.Code, r.Body.String())
	}

	// 4. Switch to auth access_rule: anon still 403, regular user 200
	rec, _ = doJSON(t, e, http.MethodPost, "/api/rpc", `{"name":"mb_add_nums","schema_name":"public","access_rule":"auth"}`, adminTok)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("update rpc failed: %d %s", rec.Code, rec.Body.String())
	}
	if r, _ := doJSON(t, e, http.MethodPost, "/api/rpc/mb_add_nums", `{"a":3,"b":4}`, ""); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for anon on auth RPC, got %d", r.Code)
	}
	if r, _ := doJSON(t, e, http.MethodPost, "/api/rpc/mb_add_nums", `{"a":3,"b":4}`, userTok); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for user on auth RPC, got %d %s", r.Code, r.Body.String())
	}
}

func TestSupabaseBuckets_SecurityAndMIMEValidation(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Create private image-only bucket
	rec, _ := doJSON(t, e, http.MethodPost, "/api/storage/buckets", `{
		"name":"avatars","public":false,"max_file_size":10240,"allowed_mime_types":["image/png"]
	}`, adminTok)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create bucket failed: %d %s", rec.Code, rec.Body.String())
	}

	uploadToBucket := func(filename, key string, content []byte, token string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if key != "" {
			_ = w.WriteField("path", key)
		}
		fw, _ := w.CreateFormFile("file", filename)
		_, _ = fw.Write(content)
		_ = w.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/storage/buckets/avatars/objects", &buf)
		req.RemoteAddr = "198.51.100.10:54321"
		req.Header.Set("Content-Type", w.FormDataContentType())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r := httptest.NewRecorder()
		e.ServeHTTP(r, req)
		return r
	}

	// 1. Spoofed HTML disguised as .png must be rejected by MIME detection
	if r := uploadToBucket("evil.png", "evil.png", []byte("<!DOCTYPE html><html><script>alert(1)</script></html>"), adminTok); r.Code != http.StatusBadRequest && r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 400/415 for spoofed HTML MIME, got %d %s", r.Code, r.Body.String())
	}

	// 2. Path traversal key must be rejected
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	if r := uploadToBucket("pic.png", "../../etc/passwd.png", pngHeader, adminTok); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal key, got %d %s", r.Code, r.Body.String())
	}

	// 3. Valid PNG upload succeeds
	if r := uploadToBucket("pic.png", "u1/pic.png", pngHeader, adminTok); r.Code != http.StatusCreated && r.Code != http.StatusOK {
		t.Fatalf("expected 201 for valid PNG upload, got %d %s", r.Code, r.Body.String())
	}

	// 4. Anonymous GET on private bucket must be denied
	reqAnon := httptest.NewRequest(http.MethodGet, "/api/storage/buckets/avatars/objects/u1/pic.png", nil)
	reqAnon.RemoteAddr = "198.51.100.10:54321"
	recAnon := httptest.NewRecorder()
	e.ServeHTTP(recAnon, reqAnon)
	if recAnon.Code != http.StatusUnauthorized && recAnon.Code != http.StatusForbidden {
		t.Fatalf("expected 401/403 for anon on private bucket, got %d", recAnon.Code)
	}

	// 5. Authorized GET succeeds with sandbox CSP & nosniff headers
	reqAuth := httptest.NewRequest(http.MethodGet, "/api/storage/buckets/avatars/objects/u1/pic.png", nil)
	reqAuth.RemoteAddr = "198.51.100.10:54321"
	reqAuth.Header.Set("Authorization", "Bearer "+adminTok)
	recAuth := httptest.NewRecorder()
	e.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized bucket read, got %d %s", recAuth.Code, recAuth.Body.String())
	}
	if !strings.Contains(recAuth.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("expected sandbox CSP header on bucket object, got %q", recAuth.Header().Get("Content-Security-Policy"))
	}
	if recAuth.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected nosniff header on bucket object")
	}
}

func TestRealtimeBroadcastAndPresence_AuthGuards(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// Anon blocked on broadcast & presence
	if r, _ := doJSON(t, e, http.MethodPost, "/api/realtime/broadcast", `{"channel":"chat","event":"msg","payload":{"text":"hi"}}`, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for anon broadcast, got %d", r.Code)
	}
	if r, _ := doJSON(t, e, http.MethodPost, "/api/realtime/presence/chat", `{"action":"track","state":{"online":true}}`, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for anon presence track, got %d", r.Code)
	}

	// Oversized broadcast payload (>64KB) rejected
	big := strings.Repeat("A", 70*1024)
	body, _ := json.Marshal(map[string]any{"channel": "chat", "event": "msg", "payload": big})
	if r, _ := doJSON(t, e, http.MethodPost, "/api/realtime/broadcast", string(body), adminTok); r.Code != http.StatusBadRequest && r.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 400/413 for oversized broadcast, got %d %s", r.Code, r.Body.String())
	}

	// Valid presence track -> list -> untrack
	if r, _ := doJSON(t, e, http.MethodPost, "/api/realtime/presence/room1", `{"action":"track","state":{"status":"online"}}`, adminTok); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for presence track, got %d %s", r.Code, r.Body.String())
	}
	rList, listData := doJSON(t, e, http.MethodGet, "/api/realtime/presence/room1", "", adminTok)
	if rList.Code != http.StatusOK {
		t.Fatalf("expected 200 for presence list, got %d %s", rList.Code, rList.Body.String())
	}
	if pres, ok := listData["presence"].(map[string]any); !ok || len(pres) == 0 {
		t.Fatalf("expected non-empty presence map, got %v", listData)
	}
	if r, _ := doJSON(t, e, http.MethodPost, "/api/realtime/presence/room1", `{"action":"untrack"}`, adminTok); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for presence untrack, got %d %s", r.Code, r.Body.String())
	}
}

func TestPocketBaseMultipartRecordUpload_PreRuleAndOrphanCleanup(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	rec, _ := doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name":"mp_docs","type":"base",
		"fields":[
			{"name":"title","type":"text","required":true},
			{"name":"attachment","type":"file","max_select":1}
		],
		"api_rules":{"create":"auth","list":"auth","view":"auth","update":"auth","delete":"auth"}
	}`, adminTok)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create mp_docs failed: %d %s", rec.Code, rec.Body.String())
	}

	sendMultipart := func(title string, token string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if title != "" {
			_ = w.WriteField("title", title)
		}
		fw, _ := w.CreateFormFile("attachment", "report.txt")
		_, _ = io.WriteString(fw, "hello multipart")
		_ = w.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/collections/mp_docs/records", &buf)
		req.RemoteAddr = "198.51.100.10:54321"
		req.Header.Set("Content-Type", w.FormDataContentType())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r := httptest.NewRecorder()
		e.ServeHTTP(r, req)
		return r
	}

	countStorageFiles := func() int {
		entries, err := os.ReadDir("./storage")
		if err != nil {
			return 0
		}
		return len(entries)
	}

	// 1. Anonymous request denied BEFORE writing file to storage
	if r := sendMultipart("Secret", ""); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for anon multipart create, got %d %s", r.Code, r.Body.String())
	}
	if n := countStorageFiles(); n != 0 {
		t.Fatalf("expected 0 orphan files after forbidden upload, found %d", n)
	}

	// 2. Authenticated request missing required 'title' fails validation AND cleans up orphan file
	if r := sendMultipart("", adminTok); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing required title, got %d %s", r.Code, r.Body.String())
	}
	if n := countStorageFiles(); n != 0 {
		t.Fatalf("expected 0 orphan files after failed create, found %d", n)
	}

	// 3. Valid authenticated multipart create succeeds and stores file
	rOK := sendMultipart("Valid Doc", adminTok)
	if rOK.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid multipart create, got %d %s", rOK.Code, rOK.Body.String())
	}
	if !strings.Contains(rOK.Body.String(), "report.txt") {
		t.Fatalf("expected stored attachment filename in response: %s", rOK.Body.String())
	}
}

func TestPocketBaseSDKv029_SchemaImportExpandAndSuperuserRefresh(t *testing.T) {
	e, _, adminTok := setupTestServer(t)

	// 1. PocketBase v0.29 superuser auth-with-password + auth-refresh
	recLogin, loginData := doJSON(t, e, http.MethodPost, "/api/collections/_superusers/auth-with-password", `{"identity":"root@sec.local","password":"StrongPassword123!"}`, "")
	if recLogin.Code != http.StatusOK {
		t.Fatalf("_superusers auth-with-password failed: %d %s", recLogin.Code, recLogin.Body.String())
	}
	suTok, _ := loginData["token"].(string)
	if suTok == "" {
		t.Fatalf("expected token from _superusers auth-with-password")
	}
	recRef, refData := doJSON(t, e, http.MethodPost, "/api/collections/_superusers/auth-refresh", `{}`, suTok)
	if recRef.Code != http.StatusOK || refData["token"] == "" {
		t.Fatalf("_superusers auth-refresh failed: %d %s", recRef.Code, recRef.Body.String())
	}

	// 2. Import PocketBase-style schema with relations (matching brrow-item items -> loan_items pattern)
	recCol1, _ := doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name":"sm_items","type":"base",
		"fields":[{"name":"name","type":"text","required":true},{"name":"qty","type":"number"}],
		"api_rules":{"list":"public","view":"public","create":"auth","update":"auth","delete":"auth"}
	}`, adminTok)
	if recCol1.Code != http.StatusCreated {
		t.Fatalf("create sm_items failed: %d %s", recCol1.Code, recCol1.Body.String())
	}
	recCol2, _ := doJSON(t, e, http.MethodPost, "/api/collections", `{
		"name":"sm_loans","type":"base",
		"fields":[
			{"name":"item","type":"relation","collection_name":"sm_items","max_select":1,"required":true},
			{"name":"status","type":"text"}
		],
		"api_rules":{"list":"public","view":"public","create":"auth","update":"auth","delete":"auth"}
	}`, adminTok)
	if recCol2.Code != http.StatusCreated {
		t.Fatalf("create sm_loans failed: %d %s", recCol2.Code, recCol2.Body.String())
	}

	// 3. Create item + loan, then query with PocketBase v0.29 params: perPage, skipTotal, sort=-created, expand=item
	recItem, itemData := doJSON(t, e, http.MethodPost, "/api/collections/sm_items/records", `{"name":"Oscilloscope","qty":5}`, adminTok)
	if recItem.Code != http.StatusCreated {
		t.Fatalf("create item failed: %d %s", recItem.Code, recItem.Body.String())
	}
	itemID, _ := itemData["id"].(string)

	recLoan, _ := doJSON(t, e, http.MethodPost, "/api/collections/sm_loans/records", `{"item":"`+itemID+`","status":"borrowed"}`, adminTok)
	if recLoan.Code != http.StatusCreated {
		t.Fatalf("create loan failed: %d %s", recLoan.Code, recLoan.Body.String())
	}

	recList, listData := doJSON(t, e, http.MethodGet, "/api/collections/sm_loans/records?page=1&perPage=30&skipTotal=1&sort=-created&expand=item", "", adminTok)
	if recList.Code != http.StatusOK {
		t.Fatalf("PB v0.29 list+expand failed: %d %s", recList.Code, recList.Body.String())
	}
	items, _ := listData["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 loan item, got %v", listData)
	}
	first, _ := items[0].(map[string]any)
	exp, _ := first["expand"].(map[string]any)
	expItem, _ := exp["item"].(map[string]any)
	if expItem == nil || expItem["name"] != "Oscilloscope" {
		t.Fatalf("expected expanded item Oscilloscope, got %v", first)
	}
	if first["created"] == nil || first["collectionName"] != "sm_loans" {
		t.Fatalf("expected PocketBase aliases (created, collectionName), got %v", first)
	}
}
