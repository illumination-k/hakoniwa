// Command hakoniwa is the entry point for Hakoniwa, a simple sandbox for
// AI agents. The only thing Hakoniwa builds itself is the checkpoint layer:
// ephemeral sessions whose workspace is snapshotted into generations on
// object storage at turn boundaries. Isolation (Kata) and lifecycle
// (kubernetes-sigs/agent-sandbox) are bought, not built.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// version is the Hakoniwa version. It is a variable so release builds can
// override it with -ldflags "-X main.version=...".
var version = "dev"

const usage = `Usage: hakoniwa <command>

Hakoniwa is a simple sandbox for AI agents: ephemeral sessions with
filesystem checkpoint generations. The design is still being written;
this binary is a placeholder that only reports its version.

Commands:
  version    Print the Hakoniwa version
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
	default:
		_, _ = fmt.Fprintf(stderr, "hakoniwa: unknown command %q\n\n%s", rest[0], usage)
		return 2
	}
}

func versionString() string {
	return "hakoniwa " + version
}
