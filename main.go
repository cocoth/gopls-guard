package main

import (
	"fmt"
	"io"
	"os"
)

var version = "dev"

var helpMessage = `Usage: gops-guard [options]
Options:
  -h, --help     Show this help message
  -version       Show version information
  -check         Check the current workspace for rule violations
`

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stdout, helpMessage)
		return 0
	}
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			_, _ = fmt.Fprintln(stdout, helpMessage)
			return 0
		case "-version", "--version":
			_, _ = fmt.Fprintln(stdout, "gops-guard", version)
			return 0
		case "-check", "--check":
			wd, err := os.Getwd()
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "gops-guard: resolve working directory: %v\n", err)
				return 1
			}
			if err := RunCLICheck(wd); err != nil {
				_, _ = fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			return 0
		}
	}

	wd, _ := os.Getwd()
	proxy := NewLSPProxy(NewRuleStore(wd), stdin, stdout, stderr)
	if err := proxy.Run(args); err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
