// Package jobs holds the Nomad job template and ACL policy, which the hub's
// setup registers.
package jobs

import _ "embed"

var (
	//go:embed go.nomad.hcl
	GoTemplate string
	//go:embed pane-cluster.policy.hcl
	HubPolicy string
)
