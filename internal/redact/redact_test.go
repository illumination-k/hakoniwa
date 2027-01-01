package redact_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/redact"
)

func TestLogs(t *testing.T) {
	t.Parallel()
	const id = "Thread-42.raw"
	key := hakoniwa.SessionPrefix("acme", id) + hakoniwa.ManifestPath(3)
	invalid := hakoniwa.ValidateSessionID(id + `"/..`)
	for _, text := range []string{
		"s3: head " + key + ": not found",
		`Put "https://storage.example/bucket/` + key + `?X-Amz-Signature=c0ffee": EOF`,
		"GET http://127.0.0.1:10000/account/container/" + key,
		invalid.Error(),
	} {
		var out bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{ReplaceAttr: redact.Attr}))
		logger.Error(text, "error", errors.New(text), "text", text, "count", 1, slog.Group("g", "error", errors.New(text)))
		if got := out.String(); strings.Contains(got, id) || strings.Contains(got, "://") || strings.Contains(got, "c0ffee") {
			t.Errorf("logged %s", got)
		}
	}
}

func TestKeepsTheRest(t *testing.T) {
	t.Parallel()
	const text = "s3: head acme/s-x/gens/0000000003.json: dial tcp 10.0.0.1:9000: connection refused"
	if got, want := redact.String(text), strings.Replace(text, "s-x", "s-[id]", 1); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
