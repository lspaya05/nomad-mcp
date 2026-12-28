// Package deploy holds the configs that setup installs and the manual guide
// copies by hand. Setup replaces the capitalized placeholders.
package deploy

import _ "embed"

var (
	//go:embed nomad.service
	NomadService string
	//go:embed nomad-server.hcl
	NomadServer string
	//go:embed nomad-client.hcl
	NomadClient string
	//go:embed pane-cluster-hub.service
	HubService string
	//go:embed policy.json
	HubPolicy string
)
