// Package scripts holds the two install scripts before a release writes its
// version and hashes into them.
package scripts

import _ "embed"

var (
	//go:embed install.sh
	Shell string
	//go:embed install.ps1
	PowerShell string
)
