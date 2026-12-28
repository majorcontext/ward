locals {
  # The image that a check runs in is its environment, so its digest keys the results.
  runners = [for repo in var.repositories : merge({
    repo = repo
    kids = [local.runner_kid]
    env  = var.check_image
  }, contains(keys(var.egress_checks), repo) ? { egress_checks = var.egress_checks[repo] } : {})]

  runner_keys = var.runner_public_key == null ? [] : [{
    kid    = local.runner_kid
    key    = var.runner_public_key
    scopes = ["runner", "check"]
  }]

  secret_names = toset(concat(["motte-key"], var.secret_names))

  server_environment = merge(var.environment, {
    WARD_LISTEN            = ":8080"
    WARD_DATA_DIR          = "/data"
    WARD_MOTTE_URL         = var.motte_url
    WARD_MOTTE_KID         = var.motte_kid
    WARD_MOTTE_KEY_FILE    = "/secrets/motte-key"
    WARD_AUDIENCE          = local.url
    WARD_TRUSTED_KEYS      = jsonencode(concat(var.trusted_keys, local.runner_keys))
    WARD_RUNNERS           = jsonencode(local.runners)
    WARD_CLONE_DISK_BUDGET = tostring(floor(var.state_disk_size_gb * 1024 * 1024 * 1024 / 2))
    }, length(var.mirrors) == 0 ? {} : {
    WARD_MIRRORS       = jsonencode(var.mirrors)
    WARD_MIRROR_EVENTS = "poll"
  })

  module_environment = merge({
    PROJECT      = var.project_id
    ZONE         = var.zone
    NAME         = var.name
    RUNNER       = var.runner_public_key == null || local.recovery ? "" : local.runner_name
    WARD_IMAGE   = var.ward_image
    PYTHON_IMAGE = var.python_image
    RCLONE_IMAGE = var.rclone_image
    OUTSIDE      = var.backup == null ? "outside:${google_storage_bucket.backup[0].name}/ward" : "outside:${var.backup.bucket}/${var.backup.prefix}"
    RESTORE      = var.restore_backup == null ? "" : var.restore_backup
    SECRET_NAMES = "\"${join(" ", local.secret_names)}\""
    }, var.backup == null ? {
    LIB = "/etc/ward/inside.sh"
  } : {})

  rclone_environment = var.backup == null ? {
    RCLONE_CONFIG_OUTSIDE_TYPE               = "google cloud storage"
    RCLONE_CONFIG_OUTSIDE_ENV_AUTH           = "true"
    RCLONE_CONFIG_OUTSIDE_BUCKET_POLICY_ONLY = "true"
    RCLONE_CONFIG_OUTSIDE_NO_CHECK_BUCKET    = "true"
    } : {
    RCLONE_CONFIG_OUTSIDE_TYPE                    = "s3"
    RCLONE_CONFIG_OUTSIDE_PROVIDER                = "Other"
    RCLONE_CONFIG_OUTSIDE_ENV_AUTH                = "true"
    RCLONE_CONFIG_OUTSIDE_SHARED_CREDENTIALS_FILE = "/key"
    RCLONE_CONFIG_OUTSIDE_ENDPOINT                = var.backup.endpoint
    RCLONE_CONFIG_OUTSIDE_REGION                  = var.backup.region
    RCLONE_CONFIG_OUTSIDE_NO_CHECK_BUCKET         = "true"
  }

  server_files = merge(
    { for name in ["lib.sh", "state-disk.sh", "start.sh", "watch.sh", "backup.sh", "backup.py", "restore.sh"] : "/etc/ward/${name}" => file("${path.module}/files/server/${name}") },
    { for name in ["ward.service", "ward-watch.service", "ward-backup.service"] : "/etc/systemd/system/${name}" => file("${path.module}/files/server/${name}") },
    var.backup == null ? { "/etc/ward/inside.sh" = file("${path.module}/files/server/inside.sh") } : {},
    {
      "/etc/ward/environment" = join("", [for k, v in local.server_environment : "${k}=${v}\n"])
      "/etc/ward/module.env"  = join("", [for k, v in local.module_environment : "${k}=${v}\n"])
      "/etc/ward/rclone.env"  = join("", [for k, v in local.rclone_environment : "${k}=${v}\n"])

      "/etc/systemd/system/ward-backup.timer" = <<-UNIT
        [Unit]
        Description=copy the state of ward outside each day, and after each start of the VM

        [Timer]
        OnBootSec=15min
        OnCalendar=*-*-* ${var.backup == null ? "03:47" : var.backup.time}:00 UTC
        Persistent=true
      UNIT
    },
  )

  cloud_config = {
    write_files = [for path, content in local.server_files : {
      path        = path
      permissions = "0644"
      content     = content
    }]
    runcmd = ["systemctl daemon-reload", "systemctl start --no-block ward.service ward-watch.service ward-backup.timer"]
  }

  server_user_data = "#cloud-config\n${jsonencode(local.cloud_config)}\n"
}

resource "google_service_account" "server" {
  project      = var.project_id
  account_id   = "${var.name}-server"
  display_name = "ward server"

  depends_on = [google_project_service.api]
}

resource "google_project_iam_member" "server_logs" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = google_service_account.server.member
}

resource "google_secret_manager_secret" "server" {
  for_each = setunion(local.secret_names, var.backup == null ? [] : ["backup-key"])

  project   = var.project_id
  secret_id = "${var.name}-${each.value}"

  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }

  depends_on = [google_project_service.api]
}

resource "google_secret_manager_secret_iam_member" "server" {
  for_each = google_secret_manager_secret.server

  project   = var.project_id
  secret_id = each.value.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.server.member
}

resource "google_compute_disk" "state" {
  project         = var.project_id
  name            = "${var.name}-state"
  zone            = var.zone
  type            = "pd-balanced"
  size            = var.state_disk_size_gb
  deletion_policy = var.deletion_protection ? "PREVENT" : "DELETE"

  depends_on = [google_project_service.api]
}

resource "google_compute_resource_policy" "snapshots" {
  project = var.project_id
  name    = "${var.name}-state"
  region  = var.region

  snapshot_schedule_policy {
    schedule {
      daily_schedule {
        days_in_cycle = 1
        start_time    = "02:00"
      }
    }

    retention_policy {
      max_retention_days    = 14
      on_source_disk_delete = "KEEP_AUTO_SNAPSHOTS"
    }

    snapshot_properties {
      storage_locations = [var.region]
    }
  }

  depends_on = [google_project_service.api]
}

resource "google_compute_disk_resource_policy_attachment" "snapshots" {
  project = var.project_id
  name    = google_compute_resource_policy.snapshots.name
  disk    = google_compute_disk.state.name
  zone    = var.zone
}

resource "terraform_data" "server" {
  input = sha256("${local.server_user_data}${var.rollout}")
}

# The disk attaches to one VM at a time, and OpenTofu deletes the old VM before it makes the new one, so two servers never
# write the state.
resource "google_compute_instance" "server" {
  project        = var.project_id
  name           = var.name
  zone           = var.zone
  machine_type   = var.machine_type
  desired_status = var.server_running ? "RUNNING" : "TERMINATED"

  allow_stopping_for_update = true

  boot_disk {
    initialize_params {
      image = "projects/cos-cloud/global/images/family/${var.cos_image_family}"
      type  = "pd-standard"
      size  = 10
    }
  }

  attached_disk {
    source      = google_compute_disk.state.id
    device_name = "state"
  }

  network_interface {
    subnetwork = google_compute_subnetwork.ward.id
  }

  service_account {
    email  = google_service_account.server.email
    scopes = ["cloud-platform"]
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    user-data              = local.server_user_data
    enable-oslogin         = "TRUE"
    block-project-ssh-keys = "TRUE"
    serial-port-enable     = "FALSE"
    google-logging-enabled = "true"
  }

  lifecycle {
    replace_triggered_by = [terraform_data.server]

    # A backup brings back rights that somebody revoked after it, so no caller may reach ward before an operator looked at it.
    # Google needs some time to apply a rule everywhere, so the rule comes in an apply of its own.
    precondition {
      condition     = var.restore_backup == null || local.edge_is_closed
      error_message = "restore_backup needs a closed edge: set recovery_source_ranges and apply first, without restore_backup. See Backup and restore in the README."
    }
  }

  depends_on = [
    google_compute_router_nat.ward,
    google_compute_security_policy.edge,
    google_project_iam_member.server_logs,
    google_secret_manager_secret_iam_member.server,
    google_storage_bucket_iam_member.backup,
  ]
}
