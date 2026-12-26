resource "google_monitoring_uptime_check_config" "ready" {
  project      = var.project_id
  display_name = "${var.name} ready"
  timeout      = "10s"
  period       = "60s"

  http_check {
    path         = "/ready"
    port         = 443
    use_ssl      = true
    validate_ssl = true
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project_id
      host       = var.hostname
    }
  }

  depends_on = [google_project_service.api]
}

resource "google_monitoring_alert_policy" "ready" {
  project               = var.project_id
  display_name          = "${var.name}: server not ready"
  combiner              = "OR"
  notification_channels = var.notification_channels

  conditions {
    display_name = "/ready fails from more than one place for 5 minutes"

    condition_threshold {
      filter                  = "resource.type = \"uptime_url\" AND metric.type = \"monitoring.googleapis.com/uptime_check/check_passed\" AND metric.labels.check_id = \"${google_monitoring_uptime_check_config.ready.uptime_check_id}\""
      comparison              = "COMPARISON_GT"
      threshold_value         = 1
      duration                = "300s"
      evaluation_missing_data = "EVALUATION_MISSING_DATA_ACTIVE"

      aggregations {
        alignment_period     = "60s"
        per_series_aligner   = "ALIGN_NEXT_OLDER"
        cross_series_reducer = "REDUCE_COUNT_FALSE"
        group_by_fields      = ["resource.label.host"]
      }

      trigger {
        count = 1
      }
    }
  }
}

locals {
  metric_prefix = replace(var.name, "-", "_")

  events = merge({
    count_read   = "Minutes in which ward_checks_waiting was read."
    check_waits  = "Minutes in which a check had waited for 10 minutes or more."
    backup_fresh = "Minutes in which the last complete backup was younger than 26 hours."
    }, length(var.mirrors) == 0 ? {} : {
    events_read  = "Minutes in which each mirrored repository was read to its newest event less than 60 seconds ago."
    mirror_fresh = "Minutes in which no change waited for its mirror for 25 minutes or more."
  })

  # An event that never happened writes no point, so a query counts an empty answer as 0.
  event_alerts = merge({
    check_waits = {
      name  = "a check waits"
      text  = "A check has waited for 10 minutes or more"
      query = "(sum(increase(${local.event_metric.check_waits}[5m])) or vector(0)) > 0"
    }
    count_read = {
      name  = "waiting checks unknown"
      text  = "ward_checks_waiting was not read for 10 minutes"
      query = "(sum(increase(${local.event_metric.count_read}[10m])) or vector(0)) < 1"
    }
    # Google looks back at most 25 hours for a metric of the log, so the server itself compares the time.
    backup_fresh = {
      name  = "no backup"
      text  = "No complete backup is known that is younger than 26 hours"
      query = "(sum(increase(${local.event_metric.backup_fresh}[10m])) or vector(0)) < 1"
    }
    }, length(var.mirrors) == 0 ? {} : {
    events_read = {
      name  = "events of motte not read"
      text  = "A mirrored repository was not read to its newest event for 5 minutes"
      query = "(sum(increase(${local.event_metric.events_read}[5m])) or vector(0)) < 1"
    }
    mirror_fresh = {
      name  = "mirror behind"
      text  = "A change waits for its mirror for 30 minutes, or its age is unknown"
      query = "(sum(increase(${local.event_metric.mirror_fresh}[5m])) or vector(0)) < 1"
    }
  })

  event_metric = { for event, _ in local.events : event => "logging_googleapis_com:user_${local.metric_prefix}_${event}{monitored_resource=\"global\"}" }
}

resource "google_logging_metric" "event" {
  for_each = local.events

  project     = var.project_id
  name        = "${local.metric_prefix}_${each.key}"
  description = each.value
  filter      = "logName=\"projects/${var.project_id}/logs/${var.name}\" AND jsonPayload.event=\"${each.key}\""

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
  }

  depends_on = [google_project_service.api]
}

resource "google_monitoring_alert_policy" "event" {
  for_each = local.event_alerts

  project               = var.project_id
  display_name          = "${var.name}: ${each.value.name}"
  combiner              = "OR"
  notification_channels = var.notification_channels

  conditions {
    display_name = each.value.text

    condition_prometheus_query_language {
      query                     = each.value.query
      duration                  = "0s"
      evaluation_interval       = "60s"
      disable_metric_validation = true
    }
  }

  depends_on = [google_logging_metric.event]
}

# Google measures this from outside the VM, so it also works when the system hangs.
resource "google_monitoring_alert_policy" "runner" {
  project               = var.project_id
  display_name          = "${var.name}: runner does not stop"
  combiner              = "OR"
  notification_channels = var.notification_channels

  conditions {
    display_name = "The runner has run for more than 6 hours"

    condition_threshold {
      filter          = "resource.type = \"gce_instance\" AND resource.labels.instance_id = \"${google_compute_instance.runner.instance_id}\" AND metric.type = \"compute.googleapis.com/instance/uptime_total\""
      comparison      = "COMPARISON_GT"
      threshold_value = 21600
      duration        = "0s"

      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MAX"
      }

      trigger {
        count = 1
      }
    }
  }
}
