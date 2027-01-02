package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func fakeClaude(t *testing.T, script string) *claude {
	t.Helper()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n"+script), 0o700)) //nolint:gosec // it has to run
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &claude{dir: t.TempDir()}
}

func testTurn(t *testing.T, said *[]string) turn {
	t.Helper()
	return turn{
		system: "system", conversation: "old", prompt: "--prompt",
		tools: newTools(t.Context(), "run", "", (&demo{}).runner(&worker{})),
		say:   func(text string) { *said = append(*said, text) },
	}
}

func TestClaudeForksTheConversation(t *testing.T) {
	c := fakeClaude(t, `
case "$*" in *"--resume old --fork-session"*) ;; *) exit 9 ;; esac
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"hello"},{"type":"tool_use"}]}}'
printf '{"type":"result","session_id":"new","result":"%s"}' "$(cat)"`)
	var said []string
	conversation, report, err := c.run(t.Context(), testTurn(t, &said))
	must(t, err)
	if conversation != "new" || report != "--prompt" || !slices.Equal(said, []string{"hello"}) {
		t.Errorf("%q, %q, %q", conversation, report, said)
	}
}

func TestClaudeFails(t *testing.T) {
	for script, want := range map[string]string{
		`echo '{"type":"result","is_error":true,"result":"no login"}'; exit 1`: "no login",
		`echo "bad flag" >&2; exit 1`:                                          "bad flag",
	} {
		var said []string
		if _, _, err := fakeClaude(t, script).run(t.Context(), testTurn(t, &said)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", script, err)
		}
	}
}
