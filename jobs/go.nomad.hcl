# The Go test template. Register one job per profile; the hub dispatches them.
#
#   nomad job run -var profile=small -var image=REGISTRY/NAME@sha256:DIGEST jobs/go.nomad.hcl
#   nomad job run -var profile=large -var image=REGISTRY/NAME@sha256:DIGEST jobs/go.nomad.hcl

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
  description = "Runner image built from images/go-runner, as name@sha256:digest"

  validation {
    # jobspec has no regex function, so look for what regex_replace removes.
    condition     = regex_replace(var.image, "@sha256:[0-9a-f]{64}$", "") != var.image
    error_message = "The image must be given by digest."
  }
}

job "go" {
  # The hub dispatches "<template>-<profile>".
  id        = "go-${var.profile}"
  name      = "go-${var.profile}"
  namespace = "pane-cluster"
  type      = "batch"

  parameterized {
    payload       = "forbidden"
    meta_required = ["run_id", "digest", "hub_url"]
  }

  group "test" {
    # Ends a run whose runner hangs. It must exceed the runner's test timeout,
    # which leaves time to download and upload.
    max_run_duration = "45m"

    # A run is tested once. The hub reports infra_error instead of retrying.
    restart {
      attempts = 0
      mode     = "fail"
    }

    reschedule {
      attempts  = 0
      unlimited = false
    }

    # An unreachable worker keeps its run, and nothing replaces it.
    disconnect {
      replace    = false
      lost_after = "720h"
    }

    task "runner" {
      driver = "docker"

      # Time between the stop signal and the kill.
      kill_timeout = "30s"

      config {
        image = var.image

        # Reaps processes that tests leave behind, and forwards signals.
        init = true

        privileged   = false
        cap_drop     = ["all"]
        security_opt = ["no-new-privileges"]
        pids_limit   = 4096
      }

      # Proves to the hub which allocation is calling. The runner reads the file,
      # which Nomad renews, so the token never enters the environment.
      identity {
        name        = "hub"
        aud         = ["pane-cluster-hub"]
        ttl         = "15m"
        file        = true
        env         = false
        change_mode = "noop"
      }

      env {
        PANE_CLUSTER_TEST_TIMEOUT = "30m"
      }

      resources {
        cpu    = var.profile == "large" ? 4000 : 2000
        memory = var.profile == "large" ? 16384 : 4096
      }
    }
  }
}
