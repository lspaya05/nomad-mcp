# A second token, only for a hub with spawn turned on. When a worker loses its
# reservation, the hub makes that node ineligible until the worker is gone.
#
# Nomad's smallest permission for that is node write on every node, which also
# allows draining and purging them. It is kept out of pane-cluster.policy.hcl so
# that a hub without spawn does not hold it.
#
#   nomad acl policy apply pane-cluster-hub-node jobs/pane-cluster-node.policy.hcl
#   nomad acl token create -name=pane-cluster-hub-node -policy=pane-cluster-hub-node -type=client

node {
  policy = "write"
}
