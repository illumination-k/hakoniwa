// Command agents is a demo of Hakoniwa: one main session that talks with the user
// and delegates work to parallel worker sessions, each in a sandbox on
// Kubernetes whose files are checkpointed after every turn.
package main

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

//go:embed index.html
var page []byte

func main() {
	addr := flag.String("listen", "127.0.0.1:3000", "there is no authentication: keep it local")
	model := flag.String("model", "", "for Claude Code, whose default it is otherwise")
	script := flag.String("script", "", "replay the answers in this file instead of running Claude Code")
	flag.Parse()
	if err := run(*addr, *model, *script); err != nil {
		log.Fatal(err)
	}
}

func run(addr, model, script string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, note, err := newAgent(model, script)
	if err != nil {
		return err
	}
	if c, ok := a.(*claude); ok {
		defer c.close()
	}
	d := newDemo(a, note, &sandboxes{
		url: cmp.Or(os.Getenv("HAKONIWA_URL"), "http://127.0.0.1:8080"),
		key: os.Getenv("HAKONIWA_API_KEY"),
	})
	go d.watch(ctx)
	server := &http.Server{Addr: addr, Handler: d.handler(ctx), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		stop() // so that a second signal ends the cleanup
		_ = server.Close()
	}()
	log.Printf("http://%s (%s)", addr, note)
	err = server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	log.Print("cleaning up")
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
	defer cancel()
	return errors.Join(err, d.close(cleanupCtx))
}

func newAgent(model, script string) (a agent, note string, err error) {
	if script == "" {
		c := &claude{model: model}
		c.dir, err = os.MkdirTemp("", "hakoniwa-demo")
		return c, "Claude Code", err
	}
	content, err := os.ReadFile(script) //nolint:gosec // named by whoever starts the demo
	if err != nil {
		return nil, "", err
	}
	a, err = newScripted(content, time.Second)
	return a, "scripted model", err
}

// handler serves the browser. Work that it starts goes on until ctx is done.
func (d *demo) handler(ctx context.Context) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("GET /events", d.stream)
	mux.HandleFunc("POST /messages", post(func(_ context.Context, in struct{ Text string }) error {
		return d.send(ctx, in.Text)
	}))
	mux.HandleFunc("POST /stop", post(func(context.Context, struct{}) error {
		d.stop()
		return nil
	}))
	mux.HandleFunc("POST /restore", post(func(ctx context.Context, in struct {
		Session string
		Gen     int64
	},
	) error {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		return d.restore(ctx, in.Session, in.Gen)
	}))
	return http.NewCrossOriginProtection().Handler(mux)
}

func post[T any](f func(context.Context, T) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in)
		if err == nil {
			err = f(r.Context(), in)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// stream sends the whole view whenever it changes.
func (d *demo) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	for {
		d.mu.Lock()
		data, err := json.Marshal(d.view)
		changed := d.changed
		d.mu.Unlock()
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}
