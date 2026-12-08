package services

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/techasit5415/microbase/internal/models"
)

// scanRows reads dynamic pgx.Rows into a slice of models.Record keyed by column name.
func scanRows(rows pgx.Rows) ([]models.Record, error) {
	fieldDescs := rows.FieldDescriptions()
	items := make([]models.Record, 0)

	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("read row values: %w", err)
		}

		rec := make(models.Record, len(fieldDescs))
		for i, fd := range fieldDescs {
			rec[fd.Name] = values[i]
		}
		items = append(items, rec)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// allowedFieldMap indexes a collection's user-defined fields by name for O(1) validation.
func allowedFieldMap(col *models.Collection) map[string]models.FieldDef {
	allowed := make(map[string]models.FieldDef, len(col.Fields)+4)
	if col.Type == "auth" {
		allowed["email"] = models.FieldDef{Name: "email", Type: "email"}
		allowed["verified"] = models.FieldDef{Name: "verified", Type: "boolean"}
		allowed["email_visibility"] = models.FieldDef{Name: "email_visibility", Type: "boolean"}
	}
	for _, f := range col.Fields {
		allowed[f.Name] = f
	}
	return allowed
}

// formatVectorLiteral encodes a float slice into pgvector's text format, e.g. "[0.1,0.2,0.3]".
func formatVectorLiteral(vec []float64) string {
	parts := make([]string, len(vec))
	for i, v := range vec {
		parts[i] = strconv.FormatFloat(v, 'f', -1, 64)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// CoerceFieldValue validates a raw JSON value against FieldDef constraints and coerces it for PostgreSQL storage.
func CoerceFieldValue(field models.FieldDef, raw any) (any, error) {
	return coerceInputValue(field, raw)
}

// coerceInputValue prepares an incoming JSON value for its target PostgreSQL column type
// and enforces server-side FieldDef schema constraints (select Values, Min/Max, Pattern, OnlyInt, Domains).
func coerceInputValue(field models.FieldDef, raw any) (any, error) {
	if raw == nil {
		return nil, nil
	}

	if err := validateFieldConstraints(field, raw); err != nil {
		return nil, err
	}

	switch field.Type {
	case "vector":
		arr, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("field %q must be an array of numbers", field.Name)
		}
		if len(arr) != field.Dimension {
			return nil, fmt.Errorf("field %q expects %d dimensions, got %d", field.Name, field.Dimension, len(arr))
		}
		vec := make([]float64, len(arr))
		for i, item := range arr {
			num, ok := item.(float64)
			if !ok {
				return nil, fmt.Errorf("field %q element %d must be a number", field.Name, i)
			}
			vec[i] = num
		}
		return formatVectorLiteral(vec), nil

	case "json", "geopoint":
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("field %q invalid json: %w", field.Name, err)
		}
		return encoded, nil

	default:
		if (field.Type == "select" || field.Type == "file" || field.Type == "relation") && field.MaxSelect > 1 {
			switch raw.(type) {
			case []any, []string:
				encoded, err := json.Marshal(raw)
				if err != nil {
					return nil, fmt.Errorf("field %q invalid multi-value array: %w", field.Name, err)
				}
				return encoded, nil
			}
		}
		return raw, nil
	}
}

func validateFieldConstraints(field models.FieldDef, raw any) error {
	switch field.Type {
	case "select":
		if len(field.Values) > 0 {
			allowedVals := make(map[string]bool, len(field.Values))
			for _, v := range field.Values {
				allowedVals[v] = true
			}
			checkChoice := func(s string) error {
				if s == "" && !field.Required {
					return nil
				}
				if !allowedVals[s] {
					return fmt.Errorf("field %q value %q is not in allowed options", field.Name, s)
				}
				return nil
			}
			switch v := raw.(type) {
			case string:
				return checkChoice(v)
			case []any:
				if field.MaxSelect > 0 && len(v) > field.MaxSelect {
					return fmt.Errorf("field %q exceeds max_select (%d)", field.Name, field.MaxSelect)
				}
				for _, item := range v {
					if err := checkChoice(fmt.Sprint(item)); err != nil {
						return err
					}
				}
				return nil
			case []string:
				if field.MaxSelect > 0 && len(v) > field.MaxSelect {
					return fmt.Errorf("field %q exceeds max_select (%d)", field.Name, field.MaxSelect)
				}
				for _, item := range v {
					if err := checkChoice(item); err != nil {
						return err
					}
				}
				return nil
			default:
				return fmt.Errorf("field %q must be a string or array of strings", field.Name)
			}
		}

	case "text", "editor":
		s, ok := raw.(string)
		if !ok {
			return nil
		}
		runeLen := float64(utf8.RuneCountInString(s))
		if field.Min != nil && (field.Required || s != "") && runeLen < *field.Min {
			return fmt.Errorf("field %q length must be >= %v", field.Name, *field.Min)
		}
		if field.Max != nil && *field.Max > 0 && runeLen > *field.Max {
			return fmt.Errorf("field %q length must be <= %v", field.Name, *field.Max)
		}
		if pat := strings.TrimSpace(field.Pattern); pat != "" && s != "" {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("field %q has invalid pattern: %w", field.Name, err)
			}
			if !re.MatchString(s) {
				return fmt.Errorf("field %q does not match required pattern", field.Name)
			}
		}

	case "number", "float", "integer":
		var num float64
		switch n := raw.(type) {
		case float64:
			num = n
		case int:
			num = float64(n)
		case int64:
			num = float64(n)
		default:
			return fmt.Errorf("field %q must be a number", field.Name)
		}
		if math.IsNaN(num) || math.IsInf(num, 0) {
			return fmt.Errorf("field %q must be a finite number", field.Name)
		}
		if (field.Type == "integer" || field.OnlyInt) && num != math.Trunc(num) {
			return fmt.Errorf("field %q must be an integer", field.Name)
		}
		if field.Min != nil && num < *field.Min {
			return fmt.Errorf("field %q must be >= %v", field.Name, *field.Min)
		}
		if field.Max != nil && num > *field.Max {
			return fmt.Errorf("field %q must be <= %v", field.Name, *field.Max)
		}

	case "email":
		s, ok := raw.(string)
		if !ok || s == "" {
			return nil
		}
		at := strings.LastIndexByte(s, '@')
		if at <= 0 || at == len(s)-1 {
			return fmt.Errorf("field %q must be a valid email address", field.Name)
		}
		domain := strings.ToLower(strings.TrimSpace(s[at+1:]))
		if err := checkDomainRestrictions(field.Name, domain, field.OnlyDomains, field.ExceptDomains); err != nil {
			return err
		}

	case "url":
		s, ok := raw.(string)
		if !ok || s == "" {
			return nil
		}
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return fmt.Errorf("field %q must be a valid http(s) URL", field.Name)
		}
		domain := strings.ToLower(u.Hostname())
		if err := checkDomainRestrictions(field.Name, domain, field.OnlyDomains, field.ExceptDomains); err != nil {
			return err
		}

	case "file":
		checkFileVal := func(s string) error {
			s = strings.TrimSpace(s)
			if s == "" {
				return nil
			}
			// Reject URI schemes (e.g. javascript:, data:, vbscript:) and path traversal in file fields (CRIT-04).
			if strings.Contains(s, ":") || strings.Contains(s, "..") || strings.ContainsAny(s, "\r\n\x00\\") {
				return fmt.Errorf("field %q contains an invalid file reference", field.Name)
			}
			if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "/api/files/") {
				return fmt.Errorf("field %q path must be a filename or /api/files/... path", field.Name)
			}
			return nil
		}
		switch v := raw.(type) {
		case string:
			return checkFileVal(v)
		case []any:
			if field.MaxSelect > 0 && len(v) > field.MaxSelect {
				return fmt.Errorf("field %q exceeds max_select (%d)", field.Name, field.MaxSelect)
			}
			for _, item := range v {
				if err := checkFileVal(fmt.Sprint(item)); err != nil {
					return err
				}
			}
		case []string:
			if field.MaxSelect > 0 && len(v) > field.MaxSelect {
				return fmt.Errorf("field %q exceeds max_select (%d)", field.Name, field.MaxSelect)
			}
			for _, item := range v {
				if err := checkFileVal(item); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("field %q must be a filename string or array of filenames", field.Name)
		}

	case "relation":
		if field.MaxSelect > 1 {
			switch arr := raw.(type) {
			case []any:
				if len(arr) > field.MaxSelect {
					return fmt.Errorf("field %q exceeds max_select (%d)", field.Name, field.MaxSelect)
				}
			case []string:
				if len(arr) > field.MaxSelect {
					return fmt.Errorf("field %q exceeds max_select (%d)", field.Name, field.MaxSelect)
				}
			}
		}
	}
	return nil
}

func checkDomainRestrictions(fieldName, domain string, onlyDomains, exceptDomains []string) error {
	if len(onlyDomains) > 0 {
		matched := false
		for _, d := range onlyDomains {
			if strings.EqualFold(strings.TrimSpace(d), domain) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("field %q domain %q is not in allowed domains", fieldName, domain)
		}
	}
	for _, d := range exceptDomains {
		if strings.EqualFold(strings.TrimSpace(d), domain) {
			return fmt.Errorf("field %q domain %q is not allowed", fieldName, domain)
		}
	}
	return nil
}

// escapeLikeLiteral escapes PostgreSQL LIKE/ILIKE metacharacters (\, %, _) in user-supplied substrings.
func escapeLikeLiteral(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
