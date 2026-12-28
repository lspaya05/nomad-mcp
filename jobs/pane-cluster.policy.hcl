# The hub's Nomad token. Apply with:
#
#   nomad namespace apply pane-cluster
#   nomad acl policy apply pane-cluster-hub jobs/pane-cluster.policy.hcl
#   nomad acl token create -name=pane-cluster-hub -policy=pane-cluster-hub
#
# list-jobs lets the hub find the child job of a run after a lost response.

namespace "pane-cluster" {
  capabilities = ["dispatch-job", "read-job", "list-jobs", "deregister-job"]
}
