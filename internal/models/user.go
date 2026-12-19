package models

import "time"

// User represents an authenticated account record.
type User struct {
	ID             string    `json:"id"`
	Email          string    `json:"email"`
	PasswordHash   string    `json:"-"` // Never expose password hash in JSON responses
	Role           string    `json:"role"`
	CollectionName string    `json:"collectionName,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	Created        time.Time `json:"created,omitempty"`
	Updated        time.Time `json:"updated,omitempty"`
}

// RegisterRequest is the payload accepted by an auth collection register endpoint.
type RegisterRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// LoginRequest is the payload accepted by a password login endpoint.
// Supports both Microbase "email" and PocketBase "identity" fields.
type LoginRequest struct {
	Identity string `json:"identity"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

// AuthResponse returns the signed JWT alongside the authenticated user profile.
// Emits both "user" (Microbase) and "record" (PocketBase SDK) keys.
type AuthResponse struct {
	Token  string `json:"token"`
	User   User   `json:"user"`
	Record *User  `json:"record,omitempty"`
}
