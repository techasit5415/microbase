package models

import "encoding/json"

// Record represents a single dynamic row in a user-defined collection.
type Record map[string]any

// ListOptions holds pagination, sorting, search, and exact-match filter parameters.
type ListOptions struct {
	Page       int
	PerPage    int
	Sort       string            // Example: "-created_at" (DESC) or "title" (ASC)
	Search     string            // Full-text search term across text columns
	Filters    map[string]string // Exact-match filters, e.g. ?filter_published=true
	FilterExpr string
	SkipTotal  bool
	AuthClaims any
}

// Normalize enforces safe defaults and upper bounds on pagination options.
func (o *ListOptions) Normalize() {
	if o.Page < 1 {
		o.Page = 1
	}
	if o.PerPage < 1 {
		o.PerPage = 20
	}
	if o.PerPage > 500 {
		o.PerPage = 500
	}
}

// Offset returns the SQL OFFSET derived from Page and PerPage.
func (o ListOptions) Offset() int {
	return (o.Page - 1) * o.PerPage
}

// ListResult wraps paginated collection records with metadata.
// MarshalJSON emits both PocketBase camelCase keys (perPage, totalItems, totalPages)
// and Microbase snake_case keys (per_page, total_items, total_pages) for full SDK parity.
type ListResult struct {
	Page       int      `json:"page"`
	PerPage    int      `json:"per_page"`
	TotalItems int64    `json:"total_items"`
	Items      []Record `json:"items"`
}

// MarshalJSON encodes both PocketBase and Microbase pagination keys.
func (r ListResult) MarshalJSON() ([]byte, error) {
	items := r.Items
	if items == nil {
		items = []Record{}
	}
	var totalPages int64
	if r.TotalItems >= 0 && r.PerPage > 0 {
		totalPages = (r.TotalItems + int64(r.PerPage) - 1) / int64(r.PerPage)
	} else if r.TotalItems < 0 {
		totalPages = -1
	}
	type wire struct {
		Page          int      `json:"page"`
		PerPage       int      `json:"perPage"`
		PerPageSnake  int      `json:"per_page"`
		TotalItems    int64    `json:"totalItems"`
		TotalSnake    int64    `json:"total_items"`
		TotalPages    int64    `json:"totalPages"`
		TotalPgSnake  int64    `json:"total_pages"`
		Items         []Record `json:"items"`
	}
	return json.Marshal(wire{
		Page:         r.Page,
		PerPage:      r.PerPage,
		PerPageSnake: r.PerPage,
		TotalItems:   r.TotalItems,
		TotalSnake:   r.TotalItems,
		TotalPages:   totalPages,
		TotalPgSnake: totalPages,
		Items:        items,
	})
}

// VectorSearchRequest is the payload accepted by POST /api/collections/:name/search/vector.
type VectorSearchRequest struct {
	Field  string    `json:"field"`  // Name of the vector column (e.g., "embedding")
	Vector []float64 `json:"vector"` // Query embedding vector
	Limit  int       `json:"limit"`  // Max results (default 10, max 100)
}
