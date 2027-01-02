package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// answer is one scripted response of the model. An answer without a tool ends
// the turn. In the input, $1 stands for the ID of the first session in the
// conversation, $2 for the second.
type answer struct {
	Text  string          `json:"text"`
	Tool  string          `json:"tool"`
	Input json.RawMessage `json:"input"`
}

// scripted replaces the model, and nothing else: what the answers run, runs.
type scripted struct {
	script map[string][]answer // by the start of the first prompt
	delay  time.Duration       // before each answer

	mu            sync.Mutex
	conversations map[string]progress
}

type progress struct {
	answers  []answer // that are left
	sessions []string
}

func newScripted(content []byte, delay time.Duration) (*scripted, error) {
	s := &scripted{delay: delay, conversations: map[string]progress{}}
	return s, json.Unmarshal(content, &s.script)
}

var sessionLine = regexp.MustCompile(`(?m)^session: (\S+)$`)

func (s *scripted) open(t turn) progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.conversation != "" {
		return s.conversations[t.conversation]
	}
	for start, answers := range s.script {
		if strings.HasPrefix(t.prompt, start) {
			return progress{answers: answers}
		}
	}
	return progress{}
}

func (s *scripted) run(ctx context.Context, t turn) (conversation, report string, err error) {
	near, far := mcp.NewInMemoryTransports()
	if _, err = t.tools.Connect(ctx, far, nil); err != nil {
		return "", "", err
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "script"}, nil).Connect(ctx, near, nil)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = client.Close() }()
	for p := s.open(t); len(p.answers) > 0; {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
		a := p.answers[0]
		p.answers = p.answers[1:]
		if a.Text != "" {
			t.say(a.Text)
		}
		if a.Tool == "" {
			conversation = rand.Text()
			s.mu.Lock()
			defer s.mu.Unlock()
			s.conversations[conversation] = p
			return conversation, a.Text, nil
		}
		input := string(a.Input)
		for i, id := range p.sessions {
			input = strings.ReplaceAll(input, fmt.Sprintf("$%d\"", i+1), id+`"`)
		}
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: a.Tool, Arguments: json.RawMessage(input)})
		if err != nil {
			return "", "", err
		}
		for _, content := range result.Content {
			if text, ok := content.(*mcp.TextContent); ok {
				for _, match := range sessionLine.FindAllStringSubmatch(text.Text, -1) {
					if !slices.Contains(p.sessions, match[1]) {
						p.sessions = append(slices.Clone(p.sessions), match[1])
					}
				}
			}
		}
	}
	return "", "", fmt.Errorf("the script has no answer to %q", t.prompt)
}
