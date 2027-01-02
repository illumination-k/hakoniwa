package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// claude runs turns in Claude Code, on this machine and with its login. It gets
// the tools of the turn over MCP and none of its own, so that only sandboxes run
// what it writes.
type claude struct {
	model string // empty for the default of Claude Code
	dir   string // empty, so that no project is picked up
	used  atomic.Bool
}

const toolTimeout = 2 * time.Hour

// message is a line of "--output-format stream-json".
type message struct {
	Type    string `json:"type"`
	Message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
}

func (c *claude) run(ctx context.Context, t turn) (conversation, report string, err error) {
	url, closeTools, err := serveTools(ctx, t.tools)
	if err != nil {
		return "", "", err
	}
	defer closeTools()
	config, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		toolServer: map[string]string{"type": "http", "url": url},
	}})
	if err != nil {
		return "", "", err
	}
	args := []string{
		"--print", "--verbose", "--output-format", "stream-json",
		"--system-prompt", t.system,
		"--setting-sources", "", "--tools", "",
		"--strict-mcp-config", "--mcp-config", string(config),
		"--permission-mode", "dontAsk", "--allowedTools", "mcp__" + toolServer,
	}
	if c.model != "" {
		args = append(args, "--model", c.model)
	}
	if t.conversation != "" {
		// A fork leaves the old conversation as it is, for restore.
		args = append(args, "--resume", t.conversation, "--fork-session")
	}
	cmd := exec.CommandContext(ctx, "claude", args...) //nolint:gosec // no shell is involved
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "MCP_TOOL_TIMEOUT="+strconv.FormatInt(toolTimeout.Milliseconds(), 10))
	cmd.Stdin = strings.NewReader(t.prompt)
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", err
	}
	c.used.Store(true)
	if err := cmd.Start(); err != nil {
		return "", "", err
	}
	result, readErr := readMessages(stdout, t.say)
	if err := cmd.Wait(); ctx.Err() != nil {
		return "", "", ctx.Err()
	} else if result == nil || result.IsError {
		if result != nil {
			return "", "", fmt.Errorf("claude: %s", result.Result)
		}
		return "", "", fmt.Errorf("claude: %w: %s", errors.Join(err, readErr), stderr.String())
	}
	return result.SessionID, result.Result, nil
}

// close deletes dir and the transcripts that Claude Code keeps of it.
func (c *claude) close() {
	defer func() { _ = os.RemoveAll(c.dir) }()
	if !c.used.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "purge", "--yes", c.dir) //nolint:gosec // no shell is involved
	if output, err := cmd.CombinedOutput(); err != nil {
		log.Printf("claude purge: %v: %s", err, output)
	}
}

// readMessages passes on what the model says and returns the message that ends
// the turn.
func readMessages(r io.Reader, say func(string)) (result *message, err error) {
	for decoder := json.NewDecoder(r); ; {
		var m message
		if err := decoder.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return result, err
		}
		switch m.Type {
		case "assistant":
			for _, block := range m.Message.Content {
				if text := strings.TrimSpace(block.Text); block.Type == "text" && text != "" {
					say(text)
				}
			}
		case "result":
			result = &m
		}
	}
}

// serveTools offers the tools to whoever knows the URL.
func serveTools(ctx context.Context, tools *mcp.Server) (url string, closeTools func(), err error) {
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	path := "/" + rand.Text()
	mux := http.NewServeMux()
	mux.Handle(path, mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return tools }, &mcp.StreamableHTTPOptions{Stateless: true},
	))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return "http://" + listener.Addr().String() + path, func() { _ = server.Close() }, nil
}
