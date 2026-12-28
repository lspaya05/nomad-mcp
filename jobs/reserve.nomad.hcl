# The reservation that a spawn run holds. It keeps the profile's memory in
# Nomad's accounting for a worker that Pane runs, and does nothing else. Linux
# and Docker only. Register one job per profile; the hub dispatches them.
#
# Nomad cannot limit what Pane's own processes use. Keep memory free on the
# worker with client.reserved (deploy/nomad-client.hcl).
#
#   nomad job run -var profile=small -var image=REGISTRY/NAME@sha256:DIGEST jobs/reserve.nomad.hcl
#   nomad job run -var profile=large -var image=REGISTRY/NAME@sha256:DIGEST jobs/reserve.nomad.hcl
#
# The image only needs a sleep command; the runner image has one.

variable "profile" {
  type        = string
  description = "Resource profile: small or large"

  validation {
    condition     = var.profile == "small" || var.profile == "large"
    error_message = "The profile must be small or large."
  }
}

variable "image" {
  type        = string
  description = "Any image with sleep, as name@sha256:digest"

  validation {
    condition     = regex_replace(var.image, "@sha256:[0-9a-f]{64}$", "") != var.image
    error_message = "The image must be given by digest."
  }
}

job "reserve" {
  # The hub dispatches "reserve-<profile>".
  id        = "reserve-${var.profile}"
  name      = "reserve-${var.profile}"
  namespace = "pane-cluster"
  type      = "batch"

  parameterized {
    payload       = "forbidden"
    meta_required = ["run_id"]
    # The hub sends these with every dispatch.
    meta_optional = ["digest", "hub_url"]
  }

  # Only workers that run Pane: a reservation on any other node ends the run.
  # Set it in the client's config (deploy/nomad-client.hcl).
  constraint {
    attribute = "${meta.pane_worker}"
    value     = "true"
  }

  group "reserve" {
    # No max_run_duration: it would take the reservation from a live worker. The
    # hub stops the job when the worker has ended.

    # Never restarted, rescheduled or replaced: the hub treats the loss of a
    # reservation as final.
    restart {
      attempts = 0
      mode     = "fail"
    }

    reschedule {
      attempts  = 0
      unlimited = false
    }

    disconnect {
      replace    = false
      lost_after = "720h"
    }

    task "reserve" {
      driver = "docker"

      kill_timeout = "5s"

      config {
        image      = var.image
        entrypoint = ["sleep"]
        args       = ["2147483647"]

        init            = true
        network_mode    = "none"
        readonly_rootfs = true
        privileged      = false
        cap_drop        = ["all"]
        security_opt    = ["no-new-privileges"]
        pids_limit      = 16
      }

      resources {
        cpu    = 100
        memory = var.profile == "large" ? 16384 : 4096
      }
    }
  }
}
