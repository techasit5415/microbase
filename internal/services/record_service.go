package services

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/techasit5415/microbase/internal/hooks"
	"github.com/techasit5415/microbase/internal/models"
	"github.com/techasit5415/microbase/internal/realtime"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrRecordNotFound = errors.New("record not found")
	ErrInvalidInput   = errors.New("invalid record input")
)

// RecordService provides dynamic CRUD and search operations for registered collections.
type RecordService struct {
	pool        *pgxpool.Pool
	collections *CollectionService
	hub         *realtime.Hub
	webhooks    *WebhookService
	hooks       *hooks.Engine
}

// SetHooks attaches an optional embedded JS hooks engine to RecordService.
func (s *RecordService) SetHooks(h *hooks.Engine) { s.hooks = h }

func NewRecordService(pool *pgxpool.Pool, colSvc *CollectionService, hub *realtime.Hub, webhooks *WebhookService) *RecordService {
	return &RecordService{pool: pool, collections: colSvc, hub: hub, webhooks: webhooks}
}

// List queries records with pagination, sorting, exact filters, and full-text search.
func (s *RecordService) List(ctx context.Context, colName string, opts models.ListOptions) (*models.ListResult, error) {
	col, err := s.collections.GetByName(ctx, colName)
	if err != nil {
		return nil, err
	}
	opts.Normalize()
	allowed := allowedFieldMap(col)
	if claims, _ := opts.AuthClaims.(*AuthClaims); claims == nil || claims.Role != "superuser" {
		for _, f := range col.Fields {
			if f.Hidden {
				delete(allowed, f.Name)
			}
		}
		if col.Type == "auth" {
			delete(allowed, "email")
		}
	}

	whereSQL, args, nextIdx, err := buildWhereClause(col, opts, allowed)
	if err != nil {
		return nil, err
	}

	var total int64 = -1
	if !opts.SkipTotal {
		countSQL := fmt.Sprintf(`SELECT COUNT(*) FROM "%s"%s`, col.Name, whereSQL)
		if err := s.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
			return nil, fmt.Errorf("count records: %w", err)
		}
	}

	orderSQL, err := buildOrderBy(opts.Sort, visibleQueryFields(allowed, opts.AuthClaims))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	selectSQL := fmt.Sprintf(`SELECT * FROM "%s"%s ORDER BY %s LIMIT $%d OFFSET $%d`,
		col.Name, whereSQL, orderSQL, nextIdx, nextIdx+1)
	args = append(args, opts.PerPage, opts.Offset())

	rows, err := s.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("query records: %w", err)
	}
	defer rows.Close()

	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}

	return &models.ListResult{
		Page:       opts.Page,
		PerPage:    opts.PerPage,
		TotalItems: total,
		Items:      items,
	}, nil
}

// GetByID fetches a single record by its ID while enforcing the collection's row-level "view" API rule.
func (s *RecordService) GetByID(ctx context.Context, colName string, rawID string, claims *AuthClaims) (models.Record, error) {
	col, err := s.collections.GetByName(ctx, colName)
	if err != nil {
		return nil, err
	}

	idVal, idErr := parseRecordID(col, rawID)
	if idErr != nil {
		return nil, idErr
	}

	ruleSQL, ruleArgs, _, ruleErr := CompileAPIRule(col, "view", claims, nil, 2)
	if ruleErr != nil {
		return nil, ruleErr
	}

	query := fmt.Sprintf(`SELECT * FROM "%s" WHERE "id" = $1`, col.Name)
	args := []any{idVal}
	if ruleSQL != "" {
		query += " AND (" + ruleSQL + ")"
		args = append(args, ruleArgs...)
	}

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get record: %w", err)
	}
	defer rows.Close()

	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		if ruleSQL != "" && s.recordExists(ctx, col.Name, idVal) {
			return nil, ErrForbidden
		}
		return nil, ErrRecordNotFound
	}
	return items[0], nil
}

func (s *RecordService) recordExists(ctx context.Context, tableName string, idVal any) bool {
	var one int
	return s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM "%s" WHERE "id" = $1`, tableName), idVal).Scan(&one) == nil
}

// FindRecordIDsReferencingFile returns all record IDs in colName where any of the fileFields equals or contains filename.
func (s *RecordService) FindRecordIDsReferencingFile(ctx context.Context, colName string, fileFields []string, filename string) ([]string, error) {
	if !models.IsValidIdentifier(colName) || len(fileFields) == 0 || strings.TrimSpace(filename) == "" {
		return nil, nil
	}
	conds := make([]string, 0, len(fileFields))
	for _, fname := range fileFields {
		if !models.IsValidIdentifier(fname) {
			continue
		}
		conds = append(conds, fmt.Sprintf(`((jsonb_typeof(to_jsonb("%s")) = 'array' AND to_jsonb("%s") ? $1) OR CAST("%s" AS TEXT) = $1 OR CAST("%s" AS TEXT) LIKE $2 ESCAPE '\')`, fname, fname, fname, fname))
	}
	if len(conds) == 0 {
		return nil, nil
	}
	query := fmt.Sprintf(`SELECT CAST("id" AS TEXT) FROM "%s" WHERE %s LIMIT 25`, colName, strings.Join(conds, " OR "))
	rows, err := s.pool.Query(ctx, query, filename, "%/"+escapeLikeLiteral(filename))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// Create validates input against the collection schema and inserts a new record.
func (s *RecordService) Create(ctx context.Context, colName string, data models.Record, claims *AuthClaims) (models.Record, error) {
	col, err := s.collections.GetByName(ctx, colName)
	if err != nil {
		return nil, err
	}
	allowed := allowedFieldMap(col)
	if col.Type == "auth" {
		if claims == nil || claims.Role != "superuser" {
			if _, ok := data["verified"]; ok {
				return nil, ErrForbidden
			}
		}
		// Never accept client-supplied token_key or password_hash directly.
		delete(data, "token_key")
		delete(data, "password_hash")
		allowed["token_key"] = models.FieldDef{Name: "token_key", Type: "text"}
		data["token_key"] = GenerateFromPattern("[a-zA-Z0-9]{32}")
		if rawPw, ok := data["password"]; ok {
			pw := fmt.Sprint(rawPw)
			if strings.TrimSpace(pw) != "" {
				hash, hashErr := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
				if hashErr != nil {
					return nil, fmt.Errorf("hash password: %w", hashErr)
				}
				allowed["password_hash"] = models.FieldDef{Name: "password_hash", Type: "text"}
				data["password_hash"] = string(hash)
			}
			delete(data, "password")
		}
	}

	if data == nil {
		data = models.Record{}
	}
	// Auto-generate PocketBase-style random string ID for text-ID collections.
	if col.IDType == "text" {
		allowed["id"] = models.FieldDef{Name: "id", Type: "text"}
		// IDs are server-generated identifiers, never client input.
		pattern := col.IDAutogeneratePattern
		if strings.TrimSpace(pattern) == "" {
			pattern = "[a-z0-9]{15}"
		}
		data["id"] = GenerateFromPattern(pattern)
	}
	// Apply PocketBase-style AutogeneratePattern on missing text fields and autodate (on_create) before required checks.
	now := time.Now().UTC()
	for _, f := range col.Fields {
		if f.Type == "text" && f.AutogeneratePattern != "" {
			val, exists := data[f.Name]
			if !exists || val == nil || strings.TrimSpace(fmt.Sprint(val)) == "" {
				data[f.Name] = GenerateFromPattern(f.AutogeneratePattern)
			}
		}
		if f.Type == "autodate" {
			// Autodate fields are server-managed (read-only): never allow client override or clearing.
			delete(data, f.Name)
			if f.OnCreate || !f.OnUpdate {
				data[f.Name] = now
			}
		}
	}

	if err := EvalCreateRuleWithDB(ctx, s.pool, col, claims, data); err != nil {
		return nil, err
	}
	if s.hooks != nil {
		if err := s.hooks.RunBefore("beforeCreate", col.Name, map[string]any{"collection": col.Name, "data": data}); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		if err := EvalCreateRuleWithDB(ctx, s.pool, col, claims, data); err != nil {
			return nil, err
		}
	}

	for _, f := range col.Fields {
		if f.Required {
			if val, exists := data[f.Name]; !exists || val == nil {
				return nil, fmt.Errorf("%w: field %q is required", ErrInvalidInput, f.Name)
			}
		}
	}

	cols, placeholders, args := make([]string, 0, len(data)), make([]string, 0, len(data)), make([]any, 0, len(data))
	idx := 1
	for key, raw := range data {
		field, ok := allowed[key]
		if !ok {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalidInput, key)
		}
		val, err := coerceInputValue(field, raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		cols = append(cols, fmt.Sprintf(`"%s"`, key))
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx))
		args = append(args, val)
		idx++
	}
	if err := s.verifyFileReferencesNotHijacked(ctx, col, data, claims); err != nil {
		return nil, err
	}

	insertSQL := fmt.Sprintf(`INSERT INTO "%s" DEFAULT VALUES RETURNING *`, col.Name)
	if len(cols) > 0 {
		insertSQL = fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s) RETURNING *`,
			col.Name, strings.Join(cols, ", "), strings.Join(placeholders, ", "))
	}

	rows, err := s.pool.Query(ctx, insertSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("insert record: %w", err)
	}
	defer rows.Close()

	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	s.publish(col, "create", col.Name, items[0])
	return items[0], nil
}

// Update modifies specified fields on an existing record and updates updated_at.
func (s *RecordService) Update(ctx context.Context, colName string, rawID string, data models.Record, claims *AuthClaims) (models.Record, error) {
	col, err := s.collections.GetByName(ctx, colName)
	if err != nil {
		return nil, err
	}
	allowed := allowedFieldMap(col)
	if col.Type == "auth" && (claims == nil || claims.Role != "superuser") {
		if _, ok := data["verified"]; ok {
			return nil, ErrForbidden
		}
		if _, ok := data["email"]; ok {
			return nil, ErrForbidden
		}
	}
	if data == nil {
		data = models.Record{}
	}
	// Passwords are never a regular schema field.
	// - A superuser may reset any auth-record password directly.
	// - A non-superuser updating their own auth record must pass the collection's update rule,
	//   own the target record (Collection + RecordID match), and supply "oldPassword" matching the stored Argon2id hash.
	// In both cases we store only an Argon2 hash and rotate token_key to invalidate existing sessions.
	if col.Type == "auth" {
		if rawPassword, supplied := data["password"]; supplied {
			isSuper := claims != nil && claims.Role == "superuser"
			password, ok := rawPassword.(string)
			if !ok || len(password) < 8 {
				return nil, fmt.Errorf("%w: password must be at least 8 characters", ErrInvalidInput)
			}
			if !isSuper {
				if claims == nil || claims.Collection != col.Name || claims.RecordID != rawID {
					return nil, ErrForbidden
				}
				if _, _, _, preRuleErr := CompileAPIRule(col, "update", claims, data, 1); preRuleErr != nil {
					return nil, preRuleErr
				}
				rawOld, hasOld := data["oldPassword"]
				if !hasOld {
					rawOld, hasOld = data["old_password"]
				}
				oldPass, _ := rawOld.(string)
				if oldPass == "" {
					return nil, ErrForbidden
				}
				var storedHash string
				idCheck, idCheckErr := parseRecordID(col, rawID)
				if idCheckErr != nil {
					return nil, idCheckErr
				}
				if err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(password_hash, '') FROM "%s" WHERE "id" = $1`, col.Name), idCheck).Scan(&storedHash); err != nil {
					return nil, ErrRecordNotFound
				}
				if storedHash == "" {
					VerifyDummyPassword(oldPass)
					return nil, ErrForbidden
				}
				if ok, vErr := VerifyPassword(oldPass, storedHash); vErr != nil || !ok {
					return nil, ErrForbidden
				}
			}
			delete(data, "oldPassword")
			delete(data, "old_password")
			hash, hashErr := HashPassword(password)
			if hashErr != nil {
				return nil, hashErr
			}
			delete(data, "password")
			data["password_hash"] = hash
			data["token_key"] = GenerateFromPattern("[a-zA-Z0-9]{50}")
			allowed["password_hash"] = models.FieldDef{Name: "password_hash", Type: "text"}
			allowed["token_key"] = models.FieldDef{Name: "token_key", Type: "text"}
		} else {
			delete(data, "oldPassword")
			delete(data, "old_password")
		}
	}
	// Autodate fields are strictly server-managed: strip any client-supplied value,
	// preserve create-only autodate fields, and refresh on_update fields automatically.
	now := time.Now().UTC()
	for _, f := range col.Fields {
		if f.Type == "autodate" {
			delete(data, f.Name)
			if f.OnUpdate {
				data[f.Name] = now
			}
		}
	}

	idVal, idErr := parseRecordID(col, rawID)
	if idErr != nil {
		return nil, idErr
	}

	// Pre-check static/update API rule before running JS hooks so unauthorized callers cannot trigger beforeUpdate.
	if _, _, _, preRuleErr := CompileAPIRule(col, "update", claims, data, 1); preRuleErr != nil {
		return nil, preRuleErr
	}

	if s.hooks != nil {
		if err := s.hooks.RunBefore("beforeUpdate", col.Name, map[string]any{"collection": col.Name, "id": rawID, "data": data}); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		// Re-enforce protected fields after hook mutations for non-superusers.
		if col.Type == "auth" && (claims == nil || claims.Role != "superuser") {
			delete(data, "verified")
			delete(data, "email")
		}
	}

	setClauses, args := make([]string, 0, len(data)+1), make([]any, 0, len(data)+1)
	if col.Type == "auth" {
		if value, supplied := data["email"]; supplied {
			email, ok := value.(string)
			addr, err := mail.ParseAddress(email)
			if !ok || err != nil || addr.Address != email {
				return nil, fmt.Errorf("%w: invalid email", ErrInvalidInput)
			}
			data["verified"] = false
		}
	}
	idx := 1
	for key, raw := range data {
		field, ok := allowed[key]
		if !ok {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalidInput, key)
		}
		val, err := coerceInputValue(field, raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		setClauses = append(setClauses, fmt.Sprintf(`"%s" = $%d`, key, idx))
		args = append(args, val)
		idx++
	}
	if len(setClauses) == 0 {
		return nil, fmt.Errorf("%w: no fields to update", ErrInvalidInput)
	}
	if err := s.verifyFileReferencesNotHijacked(ctx, col, data, claims); err != nil {
		return nil, err
	}

	setClauses = append(setClauses, `"updated_at" = NOW()`)
	args = append(args, idVal)

	ruleSQL, ruleArgs, _, ruleErr := CompileAPIRule(col, "update", claims, data, idx+1)
	if ruleErr != nil {
		return nil, ruleErr
	}

	wherePart := fmt.Sprintf(`"id" = $%d`, idx)
	if ruleSQL != "" {
		wherePart += " AND (" + ruleSQL + ")"
		args = append(args, ruleArgs...)
	}

	updateSQL := fmt.Sprintf(`UPDATE "%s" SET %s WHERE %s RETURNING *`,
		col.Name, strings.Join(setClauses, ", "), wherePart)

	rows, err := s.pool.Query(ctx, updateSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("update record: %w", err)
	}
	defer rows.Close()

	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		if ruleSQL != "" && s.recordExists(ctx, col.Name, idVal) {
			return nil, ErrForbidden
		}
		return nil, ErrRecordNotFound
	}
	s.publish(col, "update", col.Name, items[0])
	return items[0], nil
}

// ErrAtomicConditionFailed is returned when an atomic numeric adjustment fails a boundary or condition check.
var ErrAtomicConditionFailed = errors.New("atomic condition failed")

// AtomicAdjustRequest describes an atomic numeric increment/decrement with optional bounds.
type AtomicAdjustRequest struct {
	Field    string   `json:"field"`
	Delta    float64  `json:"delta"`
	MaxField string   `json:"max_field,omitempty"`
	MaxValue *float64 `json:"max_value,omitempty"`
	MinField string   `json:"min_field,omitempty"`
	MinValue *float64 `json:"min_value,omitempty"`
}

// AtomicAdjust atomically increments or decrements a numeric field in a single SQL UPDATE
// while enforcing collection "update" API rules and optional min/max bounds to prevent TOCTOU races.
func (s *RecordService) AtomicAdjust(ctx context.Context, colName string, rawID string, req AtomicAdjustRequest, claims *AuthClaims) (models.Record, error) {
	col, err := s.collections.GetByName(ctx, colName)
	if err != nil {
		return nil, err
	}

	idVal, idErr := parseRecordID(col, rawID)
	if idErr != nil {
		return nil, idErr
	}

	req.Field = strings.TrimSpace(req.Field)
	if req.Field == "" {
		return nil, fmt.Errorf("%w: field is required", ErrInvalidInput)
	}

	var targetField *models.FieldDef
	numericFields := make(map[string]models.FieldDef)
	for i := range col.Fields {
		f := col.Fields[i]
		if f.Type == "number" {
			numericFields[f.Name] = f
			if f.Name == req.Field {
				targetField = &col.Fields[i]
			}
		}
	}
	if targetField == nil {
		return nil, fmt.Errorf("%w: field %q is not a numeric field in collection %q", ErrInvalidInput, req.Field, col.Name)
	}
	if targetField.OnlyInt && req.Delta != float64(int64(req.Delta)) {
		return nil, fmt.Errorf("%w: field %q only accepts integer deltas", ErrInvalidInput, req.Field)
	}

	req.MaxField = strings.TrimSpace(req.MaxField)
	if req.MaxField != "" {
		if _, ok := numericFields[req.MaxField]; !ok {
			return nil, fmt.Errorf("%w: max_field %q is not a numeric field", ErrInvalidInput, req.MaxField)
		}
	}
	req.MinField = strings.TrimSpace(req.MinField)
	if req.MinField != "" {
		if _, ok := numericFields[req.MinField]; !ok {
			return nil, fmt.Errorf("%w: min_field %q is not a numeric field", ErrInvalidInput, req.MinField)
		}
	}

	ruleSQL, ruleArgs, nextIdx, ruleErr := CompileAPIRule(col, "update", claims, nil, 3)
	if ruleErr != nil {
		return nil, ruleErr
	}

	var deltaArg any = req.Delta
	if targetField.OnlyInt {
		deltaArg = int64(req.Delta)
	}

	args := []any{deltaArg, idVal}
	whereClauses := []string{`"id" = $2`}
	if ruleSQL != "" {
		whereClauses = append(whereClauses, "("+ruleSQL+")")
		args = append(args, ruleArgs...)
	}

	newExpr := fmt.Sprintf(`(COALESCE("%s", 0) + $1)`, targetField.Name)
	if req.MaxField != "" {
		whereClauses = append(whereClauses, fmt.Sprintf(`%s <= "%s"`, newExpr, req.MaxField))
	}
	if req.MinField != "" {
		whereClauses = append(whereClauses, fmt.Sprintf(`%s >= "%s"`, newExpr, req.MinField))
	}

	effectiveMax := req.MaxValue
	if targetField.Max != nil && (effectiveMax == nil || *targetField.Max < *effectiveMax) {
		effectiveMax = targetField.Max
	}
	if effectiveMax != nil {
		whereClauses = append(whereClauses, fmt.Sprintf(`%s <= $%d`, newExpr, nextIdx))
		args = append(args, *effectiveMax)
		nextIdx++
	}

	effectiveMin := req.MinValue
	if targetField.Min != nil && (effectiveMin == nil || *targetField.Min > *effectiveMin) {
		effectiveMin = targetField.Min
	}
	if effectiveMin != nil {
		whereClauses = append(whereClauses, fmt.Sprintf(`%s >= $%d`, newExpr, nextIdx))
		args = append(args, *effectiveMin)
		nextIdx++
	}

	updateSQL := fmt.Sprintf(
		`UPDATE "%s" SET "%s" = %s, "updated_at" = NOW() WHERE %s RETURNING *`,
		col.Name, targetField.Name, newExpr, strings.Join(whereClauses, " AND "),
	)

	rows, err := s.pool.Query(ctx, updateSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("atomic adjust record: %w", err)
	}
	defer rows.Close()

	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		if !s.recordExists(ctx, col.Name, idVal) {
			return nil, ErrRecordNotFound
		}
		if ruleSQL != "" {
			rSQL, rArgs, _, _ := CompileAPIRule(col, "update", claims, nil, 2)
			var allowed bool
			checkArgs := append([]any{idVal}, rArgs...)
			err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM "%s" WHERE "id" = $1 AND (%s))`, col.Name, rSQL), checkArgs...).Scan(&allowed)
			if err != nil || !allowed {
				return nil, ErrForbidden
			}
		}
		return nil, ErrAtomicConditionFailed
	}

	s.publish(col, "update", col.Name, items[0])
	return items[0], nil
}

// Delete removes a record by ID while enforcing the collection's row-level "delete" API rule.
func (s *RecordService) Delete(ctx context.Context, colName string, rawID string, claims *AuthClaims) error {
	col, err := s.collections.GetByName(ctx, colName)
	if err != nil {
		return err
	}

	idVal, idErr := parseRecordID(col, rawID)
	if idErr != nil {
		return idErr
	}

	ruleSQL, ruleArgs, _, ruleErr := CompileAPIRule(col, "delete", claims, nil, 2)
	if ruleErr != nil {
		return ruleErr
	}
	if s.hooks != nil {
		if err := s.hooks.RunBefore("beforeDelete", col.Name, map[string]any{"collection": col.Name, "id": rawID}); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
	}

	query := fmt.Sprintf(`DELETE FROM "%s" WHERE "id" = $1`, col.Name)
	args := []any{idVal}
	if ruleSQL != "" {
		query += " AND (" + ruleSQL + ")"
		args = append(args, ruleArgs...)
	}

	rows, err := s.pool.Query(ctx, query+" RETURNING *", args...)
	if err != nil {
		return fmt.Errorf("delete record: %w", err)
	}
	deleted, err := scanRows(rows)
	rows.Close()
	if err != nil {
		return err
	}
	if len(deleted) == 0 {
		if ruleSQL != "" && s.recordExists(ctx, col.Name, idVal) {
			return ErrForbidden
		}
		return ErrRecordNotFound
	}
	payload := map[string]any{"id": idVal}
	if s.hub != nil {
		s.hub.Publish(realtime.Event{Action: "delete", Collection: col.Name, Record: payload, Snapshot: deleted[0]})
	}
	if s.webhooks != nil {
		s.webhooks.DispatchAsync(col.Name, "delete", payload)
	}
	if s.hooks != nil {
		s.hooks.RunAfter("afterDelete", col.Name, map[string]any{"collection": col.Name, "record": payload})
	}
	return nil
}
func sanitizePublishedRecord(col *models.Collection, record any) any {
	hidden := map[string]bool{"password_hash": true, "token_key": true}
	if col != nil {
		for _, f := range col.Fields {
			if f.Hidden {
				hidden[f.Name] = true
			}
		}
	}
	switch r := record.(type) {
	case models.Record:
		clean := make(models.Record, len(r))
		for k, v := range r {
			if !hidden[k] {
				clean[k] = v
			}
		}
		return clean
	case map[string]any:
		clean := make(map[string]any, len(r))
		for k, v := range r {
			if !hidden[k] {
				clean[k] = v
			}
		}
		return clean
	default:
		return record
	}
}

func (s *RecordService) publish(col *models.Collection, action, colName string, record any) {
	safeRecord := sanitizePublishedRecord(col, record)
	if s.hub != nil {
		s.hub.Publish(realtime.Event{
			Action:     action,
			Collection: colName,
			Record:     safeRecord,
		})
	}
	if s.webhooks != nil {
		s.webhooks.DispatchAsync(colName, action, safeRecord)
	}
	if s.hooks != nil {
		switch action {
		case "create":
			s.hooks.RunAfter("afterCreate", colName, map[string]any{"collection": colName, "record": safeRecord})
		case "update":
			s.hooks.RunAfter("afterUpdate", colName, map[string]any{"collection": colName, "record": safeRecord})
		}
	}
}

// VerifyFileReferencesNotHijacked prevents a non-superuser from attaching a filename that is already
// owned by an existing record they are not authorized to view (prevents NEW-04 / F-01 File BOLA bypass).
func (s *RecordService) VerifyFileReferencesNotHijacked(ctx context.Context, col *models.Collection, data models.Record, claims *AuthClaims) error {
	return s.verifyFileReferencesNotHijacked(ctx, col, data, claims)
}

// verifyFileReferencesNotHijacked prevents a non-superuser from attaching a filename that is already
// owned by an existing record they are not authorized to view (prevents NEW-04 File BOLA bypass).
func (s *RecordService) verifyFileReferencesNotHijacked(ctx context.Context, col *models.Collection, data models.Record, claims *AuthClaims) error {
	if claims != nil && claims.Role == "superuser" {
		return nil
	}
	var filenames []string
	for _, f := range col.Fields {
		if f.Type != "file" {
			continue
		}
		raw, ok := data[f.Name]
		if !ok || raw == nil {
			continue
		}
		add := func(v string) {
			v = strings.TrimSpace(v)
			if v == "" {
				return
			}
			if idx := strings.LastIndexByte(v, '/'); idx >= 0 {
				v = v[idx+1:]
			}
			if v != "" {
				filenames = append(filenames, v)
			}
		}
		switch v := raw.(type) {
		case string:
			add(v)
		case []any:
			for _, item := range v {
				add(fmt.Sprint(item))
			}
		case []string:
			for _, item := range v {
				add(item)
			}
		}
	}
	if len(filenames) == 0 || s.collections == nil {
		return nil
	}
	cols, err := s.collections.List(ctx)
	if err != nil {
		return ErrForbidden
	}
	for _, fname := range filenames {
		for _, c := range cols {
			var fileFields []string
			for _, f := range c.Fields {
				if f.Type == "file" {
					fileFields = append(fileFields, f.Name)
				}
			}
			if len(fileFields) == 0 {
				continue
			}
			ids, findErr := s.FindRecordIDsReferencingFile(ctx, c.Name, fileFields, fname)
			if findErr != nil || len(ids) == 0 {
				continue
			}
			for _, recID := range ids {
				if _, viewErr := s.GetByID(ctx, c.Name, recID, claims); viewErr != nil {
					return ErrForbidden
				}
			}
		}
	}
	return nil
}

func parseRecordID(col *models.Collection, rawID string) (any, error) {
	if col.IDType == "text" {
		if strings.TrimSpace(rawID) == "" {
			return nil, fmt.Errorf("%w: record id cannot be empty", ErrInvalidInput)
		}
		return rawID, nil
	}
	n, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: record id must be an integer", ErrInvalidInput)
	}
	return n, nil
}
