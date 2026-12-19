package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	rpcIdentRe       = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	ErrRPCNotFound   = errors.New("rpc function is not registered")
	ErrRPCForbidden  = errors.New("access denied by rpc access rule")
)

// RPCFunction represents an explicitly allowlisted PostgreSQL function exposed via /api/rpc/:fn.
type RPCFunction struct {
	Name        string `json:"name"`
	SchemaName  string `json:"schema_name"`
	AccessRule  string `json:"access_rule"` // "public" | "auth" | "admin" | "locked"
	Description string `json:"description"`
}

// ValidateRPCIdentifier ensures schema/function names cannot escape SQL quotes or target pg_* system schemas.
func ValidateRPCIdentifier(schemaName, fnName string) error {
	schemaName = strings.ToLower(strings.TrimSpace(schemaName))
	fnName = strings.ToLower(strings.TrimSpace(fnName))
	if !rpcIdentRe.MatchString(schemaName) || !rpcIdentRe.MatchString(fnName) {
		return fmt.Errorf("%w: invalid rpc schema or function identifier", ErrInvalidInput)
	}
	if strings.HasPrefix(schemaName, "pg_") || schemaName == "information_schema" {
		return fmt.Errorf("%w: system schemas are not allowed for rpc", ErrInvalidInput)
	}
	if strings.HasPrefix(fnName, "pg_") || strings.HasPrefix(fnName, "lo_") {
		return fmt.Errorf("%w: system functions are not allowed for rpc", ErrInvalidInput)
	}
	return nil
}

// WithAuthTx runs fn inside a PostgreSQL transaction with Supabase-compatible JWT/auth session variables
// set via SET LOCAL so native PostgreSQL RLS policies and SQL functions can read current_setting('request.jwt.claims', true).
func WithAuthTx(ctx context.Context, pool *pgxpool.Pool, claims *AuthClaims, fn func(tx pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '15s'`); err != nil {
		return err
	}

	claimsPayload := map[string]any{
		"sub":        "",
		"email":      "",
		"role":       "anon",
		"collection": "",
	}
	authID := ""
	authRole := "anon"
	authCollection := ""
	if claims != nil {
		authID = claims.RecordID
		if authID == "" {
			authID = claims.UserID
		}
		authRole = claims.Role
		if authRole == "" {
			authRole = "authenticated"
		}
		authCollection = claims.Collection
		claimsPayload["sub"] = authID
		claimsPayload["email"] = claims.Email
		claimsPayload["role"] = authRole
		claimsPayload["collection"] = authCollection
	}
	rawClaims, _ := json.Marshal(claimsPayload)

	if _, err := tx.Exec(ctx, `
		SELECT
			set_config('request.jwt.claims', $1, true),
			set_config('request.auth.id', $2, true),
			set_config('request.auth.role', $3, true),
			set_config('request.auth.collection', $4, true)`,
		string(rawClaims), authID, authRole, authCollection,
	); err != nil {
		return err
	}

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RPCService manages allowlisted PostgreSQL RPC functions and safe execution.
type RPCService struct {
	pool *pgxpool.Pool
}

func NewRPCService(pool *pgxpool.Pool) *RPCService {
	return &RPCService{pool: pool}
}

func (s *RPCService) List(ctx context.Context) ([]RPCFunction, error) {
	rows, err := s.pool.Query(ctx, `SELECT name, schema_name, access_rule, description FROM _rpc_functions ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RPCFunction, 0)
	for rows.Next() {
		var f RPCFunction
		if err := rows.Scan(&f.Name, &f.SchemaName, &f.AccessRule, &f.Description); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *RPCService) Upsert(ctx context.Context, fn RPCFunction) (*RPCFunction, error) {
	fn.Name = strings.ToLower(strings.TrimSpace(fn.Name))
	fn.SchemaName = strings.ToLower(strings.TrimSpace(fn.SchemaName))
	if fn.SchemaName == "" {
		fn.SchemaName = "public"
	}
	fn.AccessRule = strings.ToLower(strings.TrimSpace(fn.AccessRule))
	if fn.AccessRule == "" {
		fn.AccessRule = "locked"
	}
	if err := ValidateRPCIdentifier(fn.SchemaName, fn.Name); err != nil {
		return nil, err
	}
	switch fn.AccessRule {
	case "public", "auth", "admin", "locked":
	default:
		return nil, fmt.Errorf("%w: access_rule must be public, auth, admin, or locked", ErrInvalidInput)
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO _rpc_functions (name, schema_name, access_rule, description)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (name) DO UPDATE SET schema_name = EXCLUDED.schema_name, access_rule = EXCLUDED.access_rule, description = EXCLUDED.description`,
		fn.Name, fn.SchemaName, fn.AccessRule, strings.TrimSpace(fn.Description),
	)
	if err != nil {
		return nil, err
	}
	return &fn, nil
}

func (s *RPCService) Delete(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM _rpc_functions WHERE name = $1`, strings.ToLower(strings.TrimSpace(name)))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRPCNotFound
	}
	return nil
}

// CheckRPCAccess enforces the registered access rule for an RPC function.
func CheckRPCAccess(accessRule string, claims *AuthClaims) error {
	if claims != nil && claims.Role == "superuser" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(accessRule)) {
	case "public":
		return nil
	case "auth":
		if claims == nil {
			return ErrRPCForbidden
		}
		return nil
	case "admin":
		if claims == nil || (claims.Role != "admin" && claims.Role != "superuser") {
			return ErrRPCForbidden
		}
		return nil
	default:
		return ErrRPCForbidden
	}
}

// Call executes an explicitly registered PostgreSQL function inside a RLS/JWT-scoped transaction.
func (s *RPCService) Call(ctx context.Context, fnName string, payload map[string]any, claims *AuthClaims) (any, error) {
	fnName = strings.ToLower(strings.TrimSpace(fnName))
	var fn RPCFunction
	err := s.pool.QueryRow(ctx, `
		SELECT name, schema_name, access_rule, description
		FROM _rpc_functions WHERE name = $1`, fnName,
	).Scan(&fn.Name, &fn.SchemaName, &fn.AccessRule, &fn.Description)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRPCNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := ValidateRPCIdentifier(fn.SchemaName, fn.Name); err != nil {
		return nil, err
	}
	if err := CheckRPCAccess(fn.AccessRule, claims); err != nil {
		return nil, err
	}

	var result []map[string]any
	err = WithAuthTx(ctx, s.pool, claims, func(tx pgx.Tx) error {
		var rows pgx.Rows
		var qErr error
		if len(payload) > 0 {
			rawJSON, mErr := json.Marshal(payload)
			if mErr != nil {
				return mErr
			}
			rows, qErr = tx.Query(ctx, fmt.Sprintf(`SELECT * FROM "%s"."%s"($1::jsonb)`, fn.SchemaName, fn.Name), string(rawJSON))
		} else {
			rows, qErr = tx.Query(ctx, fmt.Sprintf(`SELECT * FROM "%s"."%s"()`, fn.SchemaName, fn.Name))
		}
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		descs := rows.FieldDescriptions()
		result = make([]map[string]any, 0)
		for rows.Next() {
			vals, vErr := rows.Values()
			if vErr != nil {
				return vErr
			}
			row := make(map[string]any, len(descs))
			for i, fd := range descs {
				row[string(fd.Name)] = vals[i]
			}
			result = append(result, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
