package services

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/techasit5415/microbase/internal/models"
)

func VisibleRecord(col *models.Collection, claims *AuthClaims, rec models.Record) models.Record {
	out := make(models.Record, len(rec))
	for k, v := range rec {
		if k != "password_hash" && k != "token_key" {
			out[k] = v
		}
	}
	isSuper := claims != nil && claims.Role == "superuser"
	if !isSuper && col != nil {
		for _, f := range col.Fields {
			if f.Hidden {
				delete(out, f.Name)
			}
		}
		if col.Type == "auth" {
			emailVis, _ := out["email_visibility"].(bool)
			recID := fmt.Sprint(out["id"])
			isOwner := claims != nil && claims.Collection == col.Name && (claims.UserID == recID || claims.RecordID == recID)
			if !emailVis && !isOwner {
				delete(out, "email")
			}
		}
	}
	// PocketBase-compatible aliases so SDK clients reading record.created/updated/collectionName work seamlessly.
	if out["created_at"] != nil && out["created"] == nil {
		out["created"] = out["created_at"]
	}
	if out["updated_at"] != nil && out["updated"] == nil {
		out["updated"] = out["updated_at"]
	}
	if col != nil {
		if out["collectionName"] == nil {
			out["collectionName"] = col.Name
		}
		if col.ID != 0 && out["collectionId"] == nil {
			out["collectionId"] = fmt.Sprint(col.ID)
		}
	}
	return out
}

// CanViewSnapshot uses the same SQL rule semantics as normal record reads.
func (s *RecordService) CanViewSnapshot(ctx context.Context, col *models.Collection, claims *AuthClaims, snapshot any) bool {
	rule, args, _, err := CompileAPIRule(col, "view", claims, nil, 2)
	if err != nil {
		return false
	}
	if rule == "" {
		return true
	}
	if snapshot == nil {
		return false
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return false
	}
	params := append([]any{string(data)}, args...)
	query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM json_populate_record(NULL::"%s", $1::json) WHERE (%s))`, physicalTableName(col.Name), rule)
	var allowed bool
	return s.pool.QueryRow(ctx, query, params...).Scan(&allowed) == nil && allowed
}
