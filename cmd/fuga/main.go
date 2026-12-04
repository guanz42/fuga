package main

import (
	"fmt"
	"os"
)

const version = "0.1.0-dev"

func usage() {
	fmt.Println(`fuga — personal multi-agent R&D collaboration CLI

Usage:
  fuga <command> [options]

Commands:
  init      Initialize an isolated task workspace under ~/.fuga/runs/<task-id>
  run       Run the configured sequential workflow for a task
  resume    Resume a paused task after verifying process exit and input hashes
  ignore    Mark a blocking finding as IGNORED with a recorded reason
  status    Show task_status, quality_status, findings, and usage summary
  export    Export delivery.md and Tree-SHA-verified candidate.patch
  version   Print fuga version`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "-h", "--help", "help":
		usage()
	case "-v", "--version", "version":
		fmt.Printf("fuga %s\n", version)
	case "init", "run", "resume", "ignore", "status", "export":
		fmt.Fprintf(os.Stderr, "fuga %s: not implemented yet (see docs/IMPLEMENTATION.md)\n", os.Args[1])
		os.Exit(2)
	default:
		fmt.Fprintf(os.Stderr, "fuga: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}
