// Command hub will serve runs to bridges and runners. It only supports version so far.
package main

import (
	"os"

	"github.com/lspaya05/nomad-mcp/internal/version"
)

func main() {
	os.Exit(version.Main("hub", os.Args[1:], os.Stdout, os.Stderr))
}
