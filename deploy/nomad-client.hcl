# /etc/nomad.d/nomad.hcl on the Linux worker.
# Replace PI_TAILNET_IP and WORKER_TAILNET_IP (`tailscale ip -4` on each).

data_dir  = "/opt/nomad/data"
bind_addr = "127.0.0.1"

addresses {
  http = "127.0.0.1"
  rpc  = "WORKER_TAILNET_IP"
}

advertise {
  http = "127.0.0.1"
  rpc  = "WORKER_TAILNET_IP"
}

client {
  enabled = true
  servers = ["PI_TAILNET_IP:4647"]

  # For spawn only: marks this worker as one that runs Pane, so that
  # reservations are placed on it (jobs/reserve.nomad.hcl).
  # meta {
  #   pane_worker = "true"
  # }

  # Kept free for Pane, its agents and the desktop. MHz and MiB.
  reserved {
    cpu    = 2000
    memory = 8192
  }
}

plugin "docker" {
  config {
    allow_privileged = false

    volumes {
      enabled = false
    }
  }
}

acl {
  enabled = true
}

tls {
  http = true
  rpc  = true

  ca_file   = "/etc/nomad.d/tls/nomad-agent-ca.pem"
  cert_file = "/etc/nomad.d/tls/global-client-nomad.pem"
  key_file  = "/etc/nomad.d/tls/global-client-nomad-key.pem"

  verify_server_hostname = true
  verify_https_client    = true
}
