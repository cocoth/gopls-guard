package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
)

const modulePath = "github.com/cocoth/gopls-guard"

// version is replaced by the linker when building a versioned binary.
var version = "dev"

// helpMessage is the command-line usage text printed by -h and --help.
var helpMessage = `Usage: gopls-guard [options]
Options:
  -h, --help     Show this help message
  -version       Show version information
  -check         Check the current workspace for rule violations
`

// run dispatches command-line options and starts the LSP proxy by default.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			_, _ = fmt.Fprintln(stdout, helpMessage)
			return 0
		case "-version", "--version":
			_, _ = fmt.Fprintln(stdout, "gopls-guard", versionString())
			return 0
		case "-check", "--check":
			wd, err := os.Getwd()
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "gopls-guard: resolve working directory: %v\n", err)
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

// versionString returns the linker-provided version or the module version
// recorded in Go build information when installed from a versioned module.
func versionString() string {
	info, _ := debug.ReadBuildInfo()
	return resolveVersion(version, info)
}

// resolveVersion prefers an explicit linker version and otherwise uses a
// versioned build record for this module.
func resolveVersion(linkerVersion string, info *debug.BuildInfo) string {
	if linkerVersion != "" && linkerVersion != "dev" {
		return linkerVersion
	}
	if info != nil &&
		info.Main.Path == modulePath &&
		info.Main.Version != "" &&
		info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	if linkerVersion != "" {
		return linkerVersion
	}
	return "dev"
}

// main runs gopls-guard with the process arguments and standard streams.
func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
