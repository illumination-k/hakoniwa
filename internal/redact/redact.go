// Package redact removes what must not get into logs: raw session IDs, URLs
// (presigned ones are credentials) and with them the storage layout. Errors of
// the storage and Kubernetes clients contain them, so this is applied to
// everything that is logged instead of to each call.
package redact

import (
	"fmt"
	"log/slog"
	"regexp"
)

var rules = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`), "[url]"},
	// A hakoniwa.SessionPrefix, as it appears in object keys.
	{regexp.MustCompile(`/s-[a-zA-Z0-9][a-zA-Z0-9._-]*`), "/s-[id]"},
	// hakoniwa.ErrInvalidID quotes what the caller sent.
	{regexp.MustCompile(`session ID "(?:[^"\\]|\\.)*"`), `session ID "[id]"`},
}

// String returns s without the above.
func String(s string) string {
	for _, rule := range rules {
		s = rule.pattern.ReplaceAllString(s, rule.replacement)
	}
	return s
}

// Attr applies String to log messages and attributes. It is meant for
// slog.HandlerOptions.ReplaceAttr.
func Attr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(String(a.Value.String()))
	case slog.KindAny:
		switch v := a.Value.Any().(type) {
		case *slog.Source, slog.Level:
		default:
			a.Value = slog.StringValue(String(fmt.Sprint(v)))
		}
	default:
		// Numbers and times.
	}
	return a
}
