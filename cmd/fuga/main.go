package main

import (
	"fmt"
	"io"
	"os"
)

const version = "0.1.0-dev"

const (
	exitOK        = 0
	exitFailed    = 1
	exitUsageOrBl = 2
)

func usage(w io.Writer) {
	fmt.Fprintln(w, `fuga — personal multi-agent R&D collaboration CLI

Usage:
  fuga <command> [options]

Commands:
  init      Initialize an isolated task workspace under ~/.fuga/runs/<task-id>
  run       Run the configured sequential workflow for a task
  resume    Resume a paused task after verifying process exit and input hashes
  ignore    Mark a blocking finding as IGNORED with a recorded reason
  status    Show task_status, quality_status, findings, and usage summary
  export    Export delivery.md and Tree-SHA-verified candidate.patch
  version   Print fuga version

Flags:
  -h, --help     Show this help message
  -v, --version  Print fuga version`)
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsageOrBl
	}

	switch args[0] {
	case "-h", "--help", "help":
		usage(stdout)
		return exitOK
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "fuga %s\n", version)
		return exitOK
	case "init", "run", "resume", "ignore", "status", "export":
		fmt.Fprintf(stderr, "fuga %s: not implemented yet (see docs/IMPLEMENTATION.md)\n", args[0])
		return exitUsageOrBl
	default:
		fmt.Fprintf(stderr, "fuga: unknown command %q\n\n", args[0])
		usage(stderr)
		return exitUsageOrBl
	}
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}
