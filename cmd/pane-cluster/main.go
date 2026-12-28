// Command pane-cluster will be the MCP bridge. It only supports version so far.
package main

import (
	"os"

	"github.com/lspaya05/nomad-mcp/internal/version"
)

func main() {
	os.Exit(version.Main("pane-cluster", os.Args[1:], os.Stdout, os.Stderr))
}
