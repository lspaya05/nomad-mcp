// Package version holds the build version shared by the binaries.
package version

import (
	"fmt"
	"io"
)

// Version is set by: -ldflags "-X github.com/lspaya05/nomad-mcp/internal/version.Version=v1.2.3"
var Version = "dev"

// Main runs a binary that only knows the version command and returns its exit code.
func Main(name string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "version" {
		fmt.Fprintln(stdout, name, Version)
		return 0
	}
	fmt.Fprintf(stderr, "usage: %s version\n", name)
	return 2
}
