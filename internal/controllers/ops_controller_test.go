package controllers

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateSQLBackupForRestore_F02(t *testing.T) {
	dir := t.TempDir()

	writeSQL := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	rejected := []struct {
		name string
		sql  string
	}{
		{"bang_start", `\! id`},
		{"same_line_after_semicolon", `SELECT 1; \! touch /tmp/pwned;`},
		{"same_line_copy_meta", `SELECT 1; \copy users FROM '/etc/passwd'`},
		{"multiline_copy_program", "COPY (SELECT 1) TO\nPROGRAM 'touch /tmp/pwned';"},
		{"restrict_with_trailing_cmd", `\restrict abc123; \! id`},
	}

	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			p := writeSQL(tc.name+".sql", tc.sql)
			if err := validateSQLBackupForRestore(p); err == nil {
				t.Fatalf("expected %s to be rejected, but validator accepted it", tc.name)
			}
		})
	}

	accepted := []struct {
		name string
		sql  string
	}{
		{"valid_pg_dump_restrict", "\\restrict abc123\nCREATE TABLE items (id int);\n\\unrestrict abc123\n"},
		{"backslash_in_string_literal", `INSERT INTO notes (body) VALUES ('SELECT 1; \! not a command');`},
		{"copy_from_stdin", "COPY items (id) FROM stdin;\n1\n2\n\\.\n"},
	}

	for _, tc := range accepted {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			p := writeSQL(tc.name+".sql", tc.sql)
			if err := validateSQLBackupForRestore(p); err != nil {
				t.Fatalf("expected %s to be accepted, got error: %v", tc.name, err)
			}
		})
	}
}
