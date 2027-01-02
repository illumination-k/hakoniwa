package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mainPrompt = `You are the main session: you talk with the user and delegate all work to worker sessions.
Each worker has its own isolated sandbox with an empty /workspace, which starts empty and persists between its tasks. Workers see neither this conversation nor each other, so put everything they need, such as shared interfaces, into the task.
Delegate independent parts in parallel, and follow-ups to the session that did the work. Then tell the user the outcome in a few sentences. Answer in the language of the user, in plain text without Markdown.`
	workerPrompt = `You are a worker session. Do the task in /workspace of your sandbox, which has bash, git, Node.js and Python but no internet access, and check your work by running it.
Processes do not outlive the command that started them. Changes are committed for you. End with a report of a few sentences for the session that gave you the task, in its language and in plain text without Markdown.`

	// toolServer is the MCP name of the tools.
	toolServer = "hakoniwa"
	// maxOutput is how much of the end of an output the model and the browser see.
	maxOutput = 20_000
)

var (
	errBusy    = errors.New("the previous message is still being worked on")
	errUnknown = errors.New("no such session or generation")
)

// turn is what an agent works on: a prompt in a new conversation, or in one that
// an earlier turn returned and that stays as it is.
type turn struct {
	system, conversation, prompt string
	tools                        *mcp.Server
	say                          func(text string)
}

// agent runs turns. The report is the last thing it says.
type agent interface {
	run(ctx context.Context, t turn) (conversation, report string, err error)
}

// event is an entry of a transcript.
type event struct {
	Kind   string `json:"kind"` // user, text, run, checkpoint, restore or error
	Text   string `json:"text"`
	Output string `json:"output,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	Gen    int64  `json:"gen,omitempty"`
}

// worker is a session with a sandbox. mu guards it while it works, demo.mu
// guards what the browser sees.
type worker struct {
	mu            sync.Mutex
	conversation  string
	conversations map[int64]string // by generation

	ID      string  `json:"id"`
	Title   string  `json:"title"`
	State   string  `json:"state"`
	Working bool    `json:"working"`
	Gen     int64   `json:"gen"`
	Events  []event `json:"events"`
}

// demo is one main session and its workers.
type demo struct {
	agent        agent
	sandboxes    *sandboxes
	turns        sync.WaitGroup // of the main session
	conversation string         // of the main session, guarded by view.Busy

	mu      sync.Mutex
	view    view
	news    string             // what the main session has not been told yet
	cancel  context.CancelFunc // ends what view.Busy is about
	changed chan struct{}      // closed and replaced with every change
}

type view struct {
	Note     string    `json:"note"`
	Busy     bool      `json:"busy"`
	Events   []event   `json:"events"`
	Sessions []*worker `json:"sessions"`
}

func newDemo(a agent, note string, s *sandboxes) *demo {
	return &demo{
		agent: a, sandboxes: s, changed: make(chan struct{}),
		view: view{Note: note, Events: []event{}, Sessions: []*worker{}},
	}
}

func (d *demo) update(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f()
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *demo) log(events *[]event, e event) {
	d.update(func() { *events = append(*events, e) })
}

// send gives a message of the user to the main session.
func (d *demo) send(ctx context.Context, text string) error {
	ctx, cancel := context.WithCancel(ctx)
	accepted, prompt := false, text
	d.update(func() {
		if accepted = !d.view.Busy; accepted {
			d.view.Busy, d.cancel = true, cancel
			prompt, d.news = d.news+text, ""
			d.view.Events = append(d.view.Events, event{Kind: "user", Text: text})
		}
	})
	if !accepted {
		cancel()
		return errBusy
	}
	d.turns.Go(func() {
		defer cancel()
		defer d.update(func() { d.view.Busy = false })
		conversation, _, err := d.agent.run(ctx, turn{
			system: mainPrompt, conversation: d.conversation, prompt: prompt, say: d.say(&d.view.Events),
			tools: newTools(ctx, "delegate", "Give tasks to worker sessions, which work in parallel, and wait for their reports.", d.delegate),
		})
		if err != nil {
			d.log(&d.view.Events, event{Kind: "error", Text: err.Error()})
			return
		}
		d.conversation = conversation
	})
	return nil
}

// stop ends the current turn of the main session and its workers.
func (d *demo) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.view.Busy {
		d.cancel()
	}
}

// close destroys all sandboxes with what is stored of them.
func (d *demo) close(ctx context.Context) error {
	d.stop()
	d.turns.Wait()
	errs := make([]error, len(d.view.Sessions))
	var wg sync.WaitGroup
	for i, w := range d.view.Sessions {
		wg.Go(func() {
			if err := d.sandboxes.destroy(ctx, w.ID); err != nil {
				errs[i] = fmt.Errorf("session %s: %w", w.ID, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *demo) say(events *[]event) func(string) {
	return func(text string) { d.log(events, event{Kind: "text", Text: text}) }
}

// newTools offers one tool, whose calls end with ctx.
func newTools[T any](ctx context.Context, name, description string, f func(context.Context, T) (string, error)) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: toolServer}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(callCtx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
			callCtx, cancel := context.WithCancel(callCtx)
			defer cancel()
			defer context.AfterFunc(ctx, cancel)()
			text, err := f(callCtx, in)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
	return server
}

type delegateInput struct {
	Tasks []task `json:"tasks"`
}

type task struct {
	Session string `json:"session,omitempty" jsonschema:"ID of an existing session to continue. Leave it out to start a new one."`
	Title   string `json:"title" jsonschema:"A few words that name the session"`
	Task    string `json:"task" jsonschema:"The complete task"`
}

func (d *demo) find(id string) *worker {
	d.mu.Lock()
	defer d.mu.Unlock()
	if i := slices.IndexFunc(d.view.Sessions, func(w *worker) bool { return w.ID == id }); i >= 0 {
		return d.view.Sessions[i]
	}
	return nil
}

func (d *demo) delegate(ctx context.Context, in delegateInput) (string, error) {
	workers := make([]*worker, len(in.Tasks))
	for i, t := range in.Tasks {
		if t.Session == "" {
			continue
		}
		if workers[i] = d.find(t.Session); workers[i] == nil {
			return "", fmt.Errorf("%s: %w", t.Session, errUnknown)
		}
	}
	reports := make([]string, len(in.Tasks))
	var wg sync.WaitGroup
	for i, t := range in.Tasks {
		w := workers[i]
		if w == nil {
			w = &worker{
				ID: "demo-" + strings.ToLower(rand.Text()[:10]), Title: t.Title, State: "PROVISIONING",
				Events: []event{}, conversations: map[int64]string{},
			}
			d.update(func() { d.view.Sessions = append(d.view.Sessions, w) })
		}
		wg.Go(func() {
			report, err := d.work(ctx, w, t.Task)
			if err != nil {
				report = "failed: " + err.Error()
				d.log(&w.Events, event{Kind: "error", Text: err.Error()})
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			reports[i] = fmt.Sprintf("session: %s\ngeneration: %d\n\n%s", w.ID, w.Gen, report)
		})
	}
	wg.Wait()
	return strings.Join(reports, "\n\n---\n\n"), ctx.Err()
}

// work is one turn of a worker: resume the sandbox, let the model run commands
// there, and checkpoint the result.
func (d *demo) work(ctx context.Context, w *worker, task string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	d.update(func() {
		w.Working = true
		w.Events = append(w.Events, event{Kind: "user", Text: task})
	})
	defer d.update(func() { w.Working = false })
	if err := d.sandboxes.ensure(ctx, w.ID); err != nil {
		return "", err
	}
	conversation, report, err := d.agent.run(ctx, turn{
		system: workerPrompt, conversation: w.conversation, prompt: task, say: d.say(&w.Events),
		tools: newTools(ctx, "run", "Run a bash script in /workspace.", d.runner(w)),
	})
	if err != nil {
		return "", err
	}
	w.conversation = conversation
	return report, d.checkpoint(ctx, w)
}

type runInput struct {
	Script string `json:"script"`
}

func (d *demo) runner(w *worker) func(context.Context, runInput) (string, error) {
	var mu sync.Mutex // a sandbox runs one command at a time
	return func(ctx context.Context, in runInput) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		i := 0
		d.update(func() {
			i = len(w.Events)
			w.Events = append(w.Events, event{Kind: "run", Text: in.Script})
		})
		show := func(r *execResult) { d.update(func() { w.Events[i].Output = r.output() }) }
		result, err := d.sandboxes.exec(ctx, w.ID, in.Script, show)
		output, failed := "", true
		if err == nil {
			output = result.output()
			if failed = result.ExitCode == nil || *result.ExitCode != 0; failed {
				output += "\n[" + result.Status
				if result.ExitCode != nil {
					output += fmt.Sprintf(", exit code %d", *result.ExitCode)
				}
				output += "]"
			}
		}
		d.update(func() {
			if err != nil {
				output = w.Events[i].Output + "\n[" + err.Error() + "]"
			}
			w.Events[i].Output, w.Events[i].Failed = output, failed
		})
		return cmp.Or(output, "(no output)"), err
	}
}

func (r *execResult) output() string { return tail(string(r.Stdout) + string(r.Stderr) + r.Error) }

func tail(s string) string {
	if len(s) > maxOutput {
		s = "[truncated]\n" + s[len(s)-maxOutput:]
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

const commitScript = `{ git rev-parse --git-dir || git init; } >/dev/null 2>&1 &&
git add -A && { git diff --cached --quiet || { git commit -qm turn && git show --format= HEAD; }; }`

func (d *demo) checkpoint(ctx context.Context, w *worker) error {
	result, err := d.sandboxes.exec(ctx, w.ID, commitScript, func(*execResult) {})
	if err != nil {
		return err
	}
	if result.ExitCode == nil || *result.ExitCode != 0 {
		return fmt.Errorf("commit: %s", result.Stderr)
	}
	gen, err := d.sandboxes.checkpoint(ctx, w.ID)
	if err != nil {
		return err
	}
	w.conversations[gen] = w.conversation
	d.update(func() {
		w.Gen = gen
		w.Events = append(w.Events, event{Kind: "checkpoint", Gen: gen, Output: tail(string(result.Stdout))})
	})
	return nil
}

// restore takes a worker back to a generation: its files and what it remembers.
func (d *demo) restore(ctx context.Context, id string, gen int64) error {
	w := d.find(id)
	if w == nil {
		return errUnknown
	}
	if !w.mu.TryLock() {
		return errBusy
	}
	defer w.mu.Unlock()
	conversation, ok := w.conversations[gen]
	if !ok {
		return errUnknown
	}
	d.update(func() { w.Working = true })
	defer d.update(func() { w.Working = false })
	if err := d.sandboxes.restore(ctx, id, gen); err != nil {
		return err
	}
	w.conversation = conversation
	d.update(func() {
		w.Gen = gen
		w.Events = append(w.Events, event{Kind: "restore", Gen: gen})
		d.news += fmt.Sprintf("[The user took session %s back to generation %d. Its later work is undone.]\n\n", w.ID, gen)
	})
	return nil
}

// watch shows the states of the sandboxes, which also change by themselves.
func (d *demo) watch(ctx context.Context) {
	for ; ctx.Err() == nil; _ = sleep(ctx) {
		list, err := d.sandboxes.list(ctx)
		if err != nil {
			continue
		}
		states := map[string]string{}
		for _, s := range list {
			states[s.ID] = s.State
		}
		d.mu.Lock()
		stale := slices.ContainsFunc(d.view.Sessions, func(w *worker) bool { return states[w.ID] != "" && states[w.ID] != w.State })
		d.mu.Unlock()
		if stale {
			d.update(func() {
				for _, w := range d.view.Sessions {
					w.State = cmp.Or(states[w.ID], w.State)
				}
			})
		}
	}
}

// requestTimeout is for what a browser waits for.
const requestTimeout = 5 * time.Minute
