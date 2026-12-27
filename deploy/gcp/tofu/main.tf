locals {
  url = "https://${var.hostname}"

  runner_kid = "${var.name}-runner"

  services = concat([
    "certificatemanager.googleapis.com",
    "compute.googleapis.com",
    "iam.googleapis.com",
    "logging.googleapis.com",
    "monitoring.googleapis.com",
    "secretmanager.googleapis.com",
  ], var.backup == null ? ["storage.googleapis.com"] : [])
}

resource "google_project_service" "api" {
  for_each = toset(local.services)

  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}
