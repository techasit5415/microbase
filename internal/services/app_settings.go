package services

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
)

type BatchSettings struct {
	Enabled     bool `json:"enabled"`
	MaxRequests int  `json:"max_requests"`
	Timeout     int  `json:"timeout"`
}

type TrustedProxySettings struct {
	Enabled      bool     `json:"enabled"`
	Headers      []string `json:"headers"`
	TrustedCIDRs []string `json:"trusted_cidrs,omitempty"`
}

type SuperuserIPSettings struct {
	Enabled    bool     `json:"enabled"`
	AllowedIPs []string `json:"allowed_ips"`
}

// AppSettings stores PocketBase-style Application settings persisted in _settings('app_settings').
type AppSettings struct {
	AppName string `json:"app_name"`
	AppURL  string `json:"app_url"`
	// AuthCollection is the application auth collection used by OAuth and
	// legacy-compatible account flows. Empty disables those flows until one is
	// explicitly configured.
	AuthCollection string               `json:"auth_collection"`
	AccentColor    string               `json:"accent_color"`
	HideControls   bool                 `json:"hide_controls"`
	Batch          BatchSettings        `json:"batch"`
	TrustedProxy   TrustedProxySettings `json:"trusted_proxy"`
	SuperuserIPs   SuperuserIPSettings  `json:"superuser_ips"`
}

func DefaultAppSettings() AppSettings {
	return AppSettings{
		AppName:      "Microbase",
		AppURL:       "http://localhost:3000",
		AccentColor:  "#25272d",
		HideControls: false,
		Batch: BatchSettings{
			Enabled:     true,
			MaxRequests: 50,
			Timeout:     10,
		},
		TrustedProxy: TrustedProxySettings{
			Enabled: false,
			Headers: []string{"X-Forwarded-For", "X-Real-IP"},
		},
		SuperuserIPs: SuperuserIPSettings{
			Enabled:    false,
			AllowedIPs: []string{"127.0.0.1", "::1"},
		},
	}
}

var (
	appSettingsMu    sync.RWMutex
	cachedAppSetting = DefaultAppSettings()
)

// GetCachedAppSettings returns the current in-memory AppSettings snapshot.
func GetCachedAppSettings() AppSettings {
	appSettingsMu.RLock()
	defer appSettingsMu.RUnlock()
	return cachedAppSetting
}

// SetCachedAppSettings updates the in-memory AppSettings snapshot.
func SetCachedAppSettings(s AppSettings) {
	if strings.TrimSpace(s.AppName) == "" {
		s.AppName = "Microbase"
	}
	if strings.TrimSpace(s.AccentColor) == "" {
		s.AccentColor = "#25272d"
	}
	s.AuthCollection = strings.TrimSpace(s.AuthCollection)
	if s.Batch.MaxRequests <= 0 {
		s.Batch.MaxRequests = 50
	}
	if s.Batch.Timeout <= 0 {
		s.Batch.Timeout = 10
	}
	appSettingsMu.Lock()
	cachedAppSetting = s
	appSettingsMu.Unlock()
}

// LoadAppSettingsFromDB loads persisted app_settings from PostgreSQL _settings table on startup.
func LoadAppSettingsFromDB(ctx context.Context, pool *pgxpool.Pool) AppSettings {
	def := DefaultAppSettings()
	if pool == nil {
		SetCachedAppSettings(def)
		return def
	}
	var raw string
	if err := pool.QueryRow(ctx, `SELECT value FROM _settings WHERE key = 'app_settings'`).Scan(&raw); err == nil && raw != "" {
		var loaded AppSettings
		if json.Unmarshal([]byte(raw), &loaded) == nil {
			SetCachedAppSettings(loaded)
			return GetCachedAppSettings()
		}
	}
	SetCachedAppSettings(def)
	return def
}

// RealClientIP extracts the client IP respecting TrustedProxy headers only when TrustedProxy.Enabled is true
// and the direct peer (RemoteAddr) is a trusted proxy.
// When TrustedProxy is disabled or the peer is untrusted, it ignores forwarded headers and uses RemoteAddr.
func RealClientIP(c echo.Context) string {
	remoteIP := extractRemoteIP(c.Request().RemoteAddr)
	s := GetCachedAppSettings()
	if s.TrustedProxy.Enabled && isTrustedProxyPeer(remoteIP, s.TrustedProxy.TrustedCIDRs) {
		for _, hdr := range s.TrustedProxy.Headers {
			hdr = strings.TrimSpace(hdr)
			if hdr == "" {
				continue
			}
			if val := strings.TrimSpace(c.Request().Header.Get(hdr)); val != "" {
				if ip := extractClientIPFromHeader(val, s.TrustedProxy.TrustedCIDRs); ip != "" {
					return ip
				}
			}
		}
	}
	if remoteIP != "" {
		return remoteIP
	}
	return c.RealIP()
}

func extractRemoteIP(remoteAddr string) string {
	remote := strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil && host != "" {
		return host
	}
	return remote
}

func isTrustedProxyPeer(ipStr string, trustedCIDRs []string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	if len(trustedCIDRs) == 0 {
		return ip.IsLoopback() || ip.IsPrivate()
	}
	for _, rule := range trustedCIDRs {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(rule); err == nil {
			if network.Contains(ip) {
				return true
			}
			continue
		}
		if allowedIP := net.ParseIP(rule); allowedIP != nil && allowedIP.Equal(ip) {
			return true
		}
	}
	return false
}

// extractClientIPFromHeader parses a forwarded IP header right-to-left, skipping
// known trusted proxies, to prevent leftmost-IP spoofing by untrusted clients.
func extractClientIPFromHeader(headerVal string, trustedCIDRs []string) string {
	parts := strings.Split(headerVal, ",")
	var fallback string
	for i := len(parts) - 1; i >= 0; i-- {
		candidate := strings.TrimSpace(parts[i])
		if host, _, err := net.SplitHostPort(candidate); err == nil && host != "" {
			candidate = host
		}
		ip := net.ParseIP(candidate)
		if ip == nil {
			continue
		}
		fallback = ip.String()
		if !isTrustedProxyPeer(fallback, trustedCIDRs) {
			return fallback
		}
	}
	return fallback
}

// IsSuperuserIPAllowed checks whether clientIP is permitted when SuperuserIPs restriction is enabled.
func IsSuperuserIPAllowed(clientIP string) bool {
	s := GetCachedAppSettings()
	if !s.SuperuserIPs.Enabled || len(s.SuperuserIPs.AllowedIPs) == 0 {
		return true
	}
	cleanIP := strings.TrimSpace(clientIP)
	if host, _, err := net.SplitHostPort(cleanIP); err == nil {
		cleanIP = host
	}
	parsedClient := net.ParseIP(cleanIP)

	for _, rule := range s.SuperuserIPs.AllowedIPs {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		if rule == cleanIP || rule == "*" {
			return true
		}
		if strings.Contains(rule, "/") && parsedClient != nil {
			if _, cidr, err := net.ParseCIDR(rule); err == nil && cidr.Contains(parsedClient) {
				return true
			}
		}
	}
	return false
}
