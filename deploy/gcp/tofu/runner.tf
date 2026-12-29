locals {
  runner_name = "${var.name}-runner"

  runner_environment = {
    WARD_URL       = local.url
    MOTTE_URL      = var.motte_url
    KID            = local.runner_kid
    WARD_IMAGE     = var.ward_image
    CHECK_IMAGE    = var.check_image
    CHECK_MEMORY   = var.runner_check_memory
    CHECK_DISK     = var.runner_check_disk_gb
    CONCURRENCY    = var.runner_concurrency
    IMAGE_CACHE    = var.runner_cache_from_image
    EGRESS_HOSTS   = "'${join(" ", var.egress_hosts)}'"
    ROLLOUT        = "'${replace(var.runner_rollout, "'", "")}'"
    RUNSC_URL      = "https://storage.googleapis.com/gvisor/releases/release/${var.runsc.version}/x86_64/gvisor.tar.bz2"
    RUNSC_SHA512   = var.runsc.sha512
    RUNSC_PLATFORM = "kvm"
  }
}

# The runner runs code that the authors of a repository wrote. It has no service account, so its metadata server gives no
# credential of the project.
resource "google_compute_instance" "runner" {
  project      = var.project_id
  name         = local.runner_name
  zone         = var.zone
  machine_type = var.runner_machine_type

  allow_stopping_for_update = true

  boot_disk {
    # Of the values that nothing else reads, this one makes Google need a new VM. Null keeps the VM of an earlier release.
    device_name = var.runner_generation == null ? null : "runner-${var.runner_generation}"

    initialize_params {
      image = "projects/debian-cloud/global/images/family/debian-13"
      type  = "pd-balanced"
      size  = var.runner_disk_size_gb
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.ward.id
  }

  advanced_machine_features {
    enable_nested_virtualization = true
  }

  scheduling {
    provisioning_model          = "STANDARD"
    automatic_restart           = false
    on_host_maintenance         = "MIGRATE"
    instance_termination_action = "STOP"

    max_run_duration {
      seconds = var.runner_max_run_seconds
    }
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = merge(
    { for name in ["setup.sh", "idle.sh", "metadata.nft", "ward-idle.service", "egress.py", "ward-egress.service"] : "ward-${replace(name, ".", "-")}" => file("${path.module}/files/runner/${name}") },
    {
      startup-script          = file("${path.module}/files/runner/startup.sh")
      ward-module-env         = join("", [for k, v in local.runner_environment : "${k}=${v}\n"])
      enable-guest-attributes = "TRUE"
      enable-oslogin          = "TRUE"
      block-project-ssh-keys  = "TRUE"
      serial-port-enable      = "FALSE"
    },
  )

  lifecycle {
    precondition {
      condition     = var.runner_check_disk_gb * var.runner_concurrency + 10 <= var.runner_disk_size_gb
      error_message = "runner_check_disk_gb times runner_concurrency and 10 GB for the system must fit in runner_disk_size_gb."
    }
  }

  depends_on = [google_compute_router_nat.ward]
}

resource "google_project_iam_custom_role" "start_runner" {
  project     = var.project_id
  role_id     = "${replace(var.name, "-", "_")}_start_runner"
  title       = "ward start runner"
  permissions = ["compute.instances.get", "compute.instances.start"]

  depends_on = [google_project_service.api]
}

resource "google_compute_instance_iam_member" "start_runner" {
  project       = var.project_id
  zone          = var.zone
  instance_name = google_compute_instance.runner.name
  role          = google_project_iam_custom_role.start_runner.id
  member        = google_service_account.server.member

  # The binding goes with the VM, so a new VM of the same name needs a new one.
  lifecycle {
    replace_triggered_by = [google_compute_instance.runner.instance_id]
  }
}
