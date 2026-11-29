package controllers

import (
	"net/mail"
	"strings"
)

// isValidEmailAddress rejects header-injection characters and requires a bare RFC 5322 address.
func isValidEmailAddress(raw string) bool {
	if strings.ContainsAny(raw, "\r\n") {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.Contains(trimmed, "@") {
		return false
	}
	addr, err := mail.ParseAddress(trimmed)
	return err == nil && addr.Address == trimmed
}

// sanitizeSMTPHeader strips CR/LF to prevent SMTP header injection.
func sanitizeSMTPHeader(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(strings.TrimSpace(v))
}
