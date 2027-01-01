// Command hakoniwa is the command-line entry point for Hakoniwa, a simple
// sandbox for AI agents: ephemeral sandboxes whose filesystem is checkpointed
// into generations on object storage at turn boundaries. The logic lives in
// the hakoniwa library; this binary only exposes it.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

// version is the Hakoniwa version. It is a variable so release builds can
// override it with -ldflags "-X main.version=...".
var version = "dev"

const usage = `Usage: hakoniwa <command>

Hakoniwa is a simple sandbox for AI agents: ephemeral sessions with
filesystem checkpoint generations. This binary serves the Go library as a
JSON API.

Commands:
  serve [-config file]    Run the API server on Kubernetes
  version                 Print the Hakoniwa version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hakoniwa", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print the Hakoniwa version")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, versionString())
		return 0
	}
	rest := fs.Args()
	if len(rest) == 0 {
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	}
	switch rest[0] {
	case "version":
		_, _ = fmt.Fprintln(stdout, versionString())
		return 0
	case "serve":
		return runServe(rest[1:], stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "hakoniwa: unknown command %q\n\n%s", rest[0], usage)
		return 2
	}
}

func runServe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("hakoniwa serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "YAML file; "+envPrefix+"* variables take precedence")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "hakoniwa serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	setUpLogging(stderr)
	c, err := loadConfig(*path, os.LookupEnv)
	if err != nil {
		slog.Error("configuration", "error", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := serve(ctx, c); err != nil {
		slog.Error("serve", "error", err)
		return 1
	}
	return 0
}

func versionString() string {
	return "hakoniwa " + version
}
