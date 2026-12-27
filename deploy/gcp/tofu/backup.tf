resource "google_storage_bucket" "backup" {
  count = var.backup == null ? 1 : 0

  project                     = var.project_id
  name                        = "${var.project_id}-${var.name}-backup"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = !var.deletion_protection
  deletion_policy             = var.deletion_protection ? "PREVENT" : "DELETE"

  soft_delete_policy {
    retention_duration_seconds = 7 * 24 * 60 * 60
  }

  lifecycle_rule {
    condition {
      age = var.backup_retention_days
    }
    action {
      type = "Delete"
    }
  }

  depends_on = [google_project_service.api]
}

# An overwrite needs the right to delete, so a thief of this account can add a copy and cannot change one.
resource "google_storage_bucket_iam_member" "backup" {
  for_each = var.backup == null ? toset(["roles/storage.objectCreator", "roles/storage.objectViewer"]) : []

  bucket = google_storage_bucket.backup[0].name
  role   = each.value
  member = google_service_account.server.member
}
