// Package main implements the gopls-guard command-line application.
//
// The command checks Go import boundaries from a workspace's goarch.json or
// runs as a proxy in front of gopls to report violations in the editor.
//
// The root package is an executable (package main), so other Go modules cannot
// import it as a library.
package main
