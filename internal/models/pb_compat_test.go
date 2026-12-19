package models

import (
	"encoding/json"
	"testing"
)

func TestListResultDualCaseJSON(t *testing.T) {
	res := ListResult{
		Page:       2,
		PerPage:    30,
		TotalItems: 65,
		Items:      []Record{{"id": "abc123"}},
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if m["perPage"] != float64(30) || m["per_page"] != float64(30) {
		t.Fatalf("expected perPage=30 and per_page=30, got %v / %v", m["perPage"], m["per_page"])
	}
	if m["totalItems"] != float64(65) || m["total_items"] != float64(65) {
		t.Fatalf("expected totalItems=65, got %v", m["totalItems"])
	}
	if m["totalPages"] != float64(3) || m["total_pages"] != float64(3) {
		t.Fatalf("expected totalPages=3, got %v", m["totalPages"])
	}
}

func TestListOptionsNormalizeMax500(t *testing.T) {
	opts := ListOptions{Page: 0, PerPage: 999}
	opts.Normalize()
	if opts.Page != 1 || opts.PerPage != 500 {
		t.Fatalf("expected page=1 perPage=500, got %d/%d", opts.Page, opts.PerPage)
	}
}
