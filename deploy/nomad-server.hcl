# /etc/nomad.d/nomad.hcl on the Pi: one server, no jobs run here.
# Replace PI_TAILNET_IP (`tailscale ip -4`) and GOSSIP_KEY
# (`nomad operator gossip keyring generate`).

data_dir  = "/opt/nomad/data"
bind_addr = "127.0.0.1"

# The HTTP API stays on this machine. Workers reach only the RPC port.
addresses {
  http = "127.0.0.1"
  rpc  = "PI_TAILNET_IP"
  serf = "PI_TAILNET_IP"
}

advertise {
  http = "127.0.0.1"
  rpc  = "PI_TAILNET_IP"
  serf = "PI_TAILNET_IP"
}

server {
  enabled          = true
  bootstrap_expect = 1
  encrypt          = "GOSSIP_KEY"

  # The hub finds an earlier child job while Nomad remembers it. Never lower
  # this below 4h, and do not force "nomad system gc".
  job_gc_threshold = "4h"
}

acl {
  enabled = true
}

# mTLS: without it any device on the tailnet could join as a worker.
tls {
  http = true
  rpc  = true

  ca_file   = "/etc/nomad.d/tls/nomad-agent-ca.pem"
  cert_file = "/etc/nomad.d/tls/global-server-nomad.pem"
  key_file  = "/etc/nomad.d/tls/global-server-nomad-key.pem"

  verify_server_hostname = true
  verify_https_client    = true
}
