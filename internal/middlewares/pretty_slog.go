package middlewares

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
)

const (
	ansiReset  = "\033[0m"
	ansiDim    = "\033[2m"
	ansiBold   = "\033[1m"
	ansiRed    = "\033[31m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiBlue   = "\033[34m"
	ansiCyan   = "\033[36m"
)

// PrettyLogHandler is a clean, human-readable CLI slog.Handler with compact timestamps,
// color-coded levels, and aligned HTTP access log lines.
type PrettyLogHandler struct {
	mu      *sync.Mutex
	out     io.Writer
	level   slog.Level
	noColor bool
	attrs   []slog.Attr
}

// NewPrettyLogHandler constructs a readable CLI slog handler (respects NO_COLOR env var).
func NewPrettyLogHandler(out io.Writer, level slog.Level) *PrettyLogHandler {
	return &PrettyLogHandler{
		mu:      &sync.Mutex{},
		out:     out,
		level:   level,
		noColor: strings.TrimSpace(os.Getenv("NO_COLOR")) != "",
	}
}

func (h *PrettyLogHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.level
}

func (h *PrettyLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cp := *h
	cp.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return &cp
}

func (h *PrettyLogHandler) WithGroup(_ string) slog.Handler {
	return h
}

func (h *PrettyLogHandler) color(code, text string) string {
	if h.noColor {
		return text
	}
	return code + text + ansiReset
}

func (h *PrettyLogHandler) Handle(_ context.Context, r slog.Record) error {
	ts := h.color(ansiDim, r.Time.Format("15:04:05"))

	// Collect all attributes into an ordered slice and map for clean formatting.
	allAttrs := make([]slog.Attr, 0, len(h.attrs)+r.NumAttrs())
	allAttrs = append(allAttrs, h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		allAttrs = append(allAttrs, a)
		return true
	})

	// Special compact aligned layout for HTTP request logs.
	if r.Message == "http request" {
		m := make(map[string]string, len(allAttrs))
		var statusInt int64
		for _, a := range allAttrs {
			if a.Key == "status" {
				statusInt = a.Value.Int64()
			}
			m[a.Key] = a.Value.String()
		}
		statusColor := ansiGreen
		switch {
		case statusInt >= 500:
			statusColor = ansiRed
		case statusInt >= 400:
			statusColor = ansiYellow
		case statusInt >= 300:
			statusColor = ansiCyan
		}
		statusStr := h.color(ansiBold+statusColor, fmt.Sprintf("%3d", statusInt))
		method := fmt.Sprintf("%-6s", m["method"])
		path := m["path"]
		latency := h.color(ansiDim, m["latency"])

		var extras []string
		if auth := m["auth"]; auth != "" {
			extras = append(extras, h.color(ansiCyan, auth))
		}
		if ip := m["ip"]; ip != "" && statusInt >= 400 {
			extras = append(extras, h.color(ansiDim, "ip="+ip))
		}
		if msg := m["message"]; msg != "" && statusInt >= 400 {
			extras = append(extras, h.color(statusColor, msg))
		}
		extraStr := ""
		if len(extras) > 0 {
			extraStr = "  " + strings.Join(extras, " ")
		}

		h.mu.Lock()
		_, err := fmt.Fprintf(h.out, "%s %s %s %-36s %6s%s\n", ts, statusStr, method, path, latency, extraStr)
		h.mu.Unlock()
		return err
	}

	var lvlLabel string
	switch {
	case r.Level >= slog.LevelError:
		lvlLabel = h.color(ansiBold+ansiRed, "ERROR")
	case r.Level >= slog.LevelWarn:
		lvlLabel = h.color(ansiBold+ansiYellow, "WARN ")
	case r.Level >= slog.LevelInfo:
		lvlLabel = h.color(ansiBold+ansiBlue, "INFO ")
	default:
		lvlLabel = h.color(ansiDim, "DEBUG")
	}

	var kv []string
	for _, a := range allAttrs {
		if a.Key == "" {
			continue
		}
		kv = append(kv, fmt.Sprintf("%s=%s", h.color(ansiDim, a.Key), a.Value.String()))
	}
	attrStr := ""
	if len(kv) > 0 {
		attrStr = "  " + strings.Join(kv, " ")
	}

	h.mu.Lock()
	_, err := fmt.Fprintf(h.out, "%s %s %s%s\n", ts, lvlLabel, r.Message, attrStr)
	h.mu.Unlock()
	return err
}
