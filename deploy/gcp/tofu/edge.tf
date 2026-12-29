resource "google_compute_global_address" "edge" {
  project = var.project_id
  name    = "${var.name}-edge"

  depends_on = [google_project_service.api]
}

resource "google_certificate_manager_dns_authorization" "ward" {
  project = var.project_id
  name    = var.name
  domain  = var.hostname

  depends_on = [google_project_service.api]
}

resource "google_certificate_manager_certificate" "ward" {
  project = var.project_id
  name    = var.name

  managed {
    domains            = [var.hostname]
    dns_authorizations = [google_certificate_manager_dns_authorization.ward.id]
  }
}

resource "google_certificate_manager_certificate_map" "ward" {
  project = var.project_id
  name    = var.name

  depends_on = [google_project_service.api]
}

resource "google_certificate_manager_certificate_map_entry" "ward" {
  project      = var.project_id
  name         = var.name
  map          = google_certificate_manager_certificate_map.ward.name
  hostname     = var.hostname
  certificates = [google_certificate_manager_certificate.ward.id]
}

locals {
  recovery = length(var.recovery_source_ranges) > 0

  # In a recovery the runner stays out too.
  source_ranges = local.recovery ? var.recovery_source_ranges : contains(var.allowed_source_ranges, "*") ? [] : concat(
    ["${google_compute_address.nat.address}/32"], var.allowed_source_ranges,
  )

  # Cloud Armor takes at most 5 conditions in one expression. The uptime check of Google comes from many addresses, so
  # /ready has a rule of its own when the API has limits.
  ready_rule = "request.path == '/ready'"
  edge_rules = length(local.source_ranges) == 0 ? ["(request.path.startsWith('/v1/') || ${local.ready_rule})"] : concat([local.ready_rule], [
    for group in chunklist(local.source_ranges, 4) : "request.path.startsWith('/v1/') && (${join(" || ", [for r in group : "inIpRange(origin.ip, '${r}')"])})"
  ])

  # Every rule of the closed edge, and every rule that works now, before this apply. Each part counts, because one more rule,
  # a rule in preview or the address of an earlier operator lets somebody in.
  closed_rules = sort(concat(
    [for i, e in local.edge_rules : jsonencode([1000 + i, "throttle", false, [e], []])],
    [jsonencode([2147483647, "deny(404)", false, [], ["*"]])],
  ))
  live_rules = sort([for r in try(data.google_compute_security_policy.live[0].rule, []) : jsonencode([
    r.priority, r.action, r.preview,
    flatten([for m in r.match : [for e in m.expr : e.expression]]),
    flatten([for m in r.match : [for c in m.config : sort(c.src_ip_ranges)]]),
  ])])
  edge_is_closed = local.recovery && local.live_rules == local.closed_rules
}

data "google_compute_security_policy" "live" {
  count = var.restore_backup == null ? 0 : 1

  project = var.project_id
  name    = "${var.name}-edge"
}

resource "google_compute_security_policy" "edge" {
  project = var.project_id
  name    = "${var.name}-edge"
  type    = "CLOUD_ARMOR"

  # A list of what passes, because ward decodes %6d in a path and a rule that names /metrics would miss /%6detrics. Each rule
  # costs money, so one rule holds the paths, the addresses and the limit where it can. A client over the limit gets 429 from this rule, never the 404.
  dynamic "rule" {
    for_each = local.edge_rules

    content {
      priority    = 1000 + rule.key
      action      = "throttle"
      description = "The API and /ready. /metrics needs no token and stays private."

      match {
        expr {
          expression = rule.value
        }
      }

      rate_limit_options {
        conform_action = "allow"
        exceed_action  = "deny(429)"
        enforce_on_key = "IP"

        rate_limit_threshold {
          count        = var.requests_per_minute
          interval_sec = 60
        }
      }
    }
  }

  rule {
    priority    = 2147483647
    action      = "deny(404)"
    description = "Every other path, and the API for every address outside the limits."

    match {
      versioned_expr = "SRC_IPS_V1"

      config {
        src_ip_ranges = ["*"]
      }
    }
  }

  lifecycle {
    precondition {
      condition     = !anytrue([for r in var.recovery_source_ranges : try(cidrhost("${google_compute_address.nat.address}/${split("/", r)[1]}", 0) == cidrhost(r, 0), false)])
      error_message = "recovery_source_ranges holds the address of the NAT, so the runner would reach ward in the recovery."
    }
  }

  depends_on = [google_project_service.api]
}

resource "google_compute_network_endpoint_group" "server" {
  project               = var.project_id
  name                  = var.name
  zone                  = var.zone
  network               = google_compute_network.ward.id
  subnetwork            = google_compute_subnetwork.ward.id
  network_endpoint_type = "GCE_VM_IP_PORT"
}

# Google drops the endpoint when the VM goes, so a new VM of the same name needs a new endpoint.
resource "google_compute_network_endpoint" "server" {
  project                = var.project_id
  network_endpoint_group = google_compute_network_endpoint_group.server.name
  zone                   = var.zone
  instance               = google_compute_instance.server.name
  ip_address             = google_compute_instance.server.network_interface[0].network_ip
  port                   = 8080

  lifecycle {
    replace_triggered_by = [google_compute_instance.server.instance_id]
  }
}

resource "google_compute_health_check" "edge" {
  project             = var.project_id
  name                = "${var.name}-edge"
  check_interval_sec  = 10
  timeout_sec         = 5
  healthy_threshold   = 1
  unhealthy_threshold = 3

  http_health_check {
    port         = 8080
    request_path = "/ready"
  }

  depends_on = [google_project_service.api]
}

resource "google_compute_backend_service" "ward" {
  project                         = var.project_id
  name                            = var.name
  load_balancing_scheme           = "EXTERNAL_MANAGED"
  protocol                        = "HTTP"
  timeout_sec                     = 120
  connection_draining_timeout_sec = 0
  health_checks                   = [google_compute_health_check.edge.id]
  security_policy                 = google_compute_security_policy.edge.id

  backend {
    group                 = google_compute_network_endpoint_group.server.id
    balancing_mode        = "RATE"
    max_rate_per_endpoint = 1000
  }

  # The log of a denied request is a sample of this log, so a lower rate loses some.
  log_config {
    enable      = true
    sample_rate = var.request_log_sample_rate
  }
}

resource "google_compute_url_map" "ward" {
  project         = var.project_id
  name            = var.name
  default_service = google_compute_backend_service.ward.id
}

resource "google_compute_ssl_policy" "ward" {
  project         = var.project_id
  name            = var.name
  profile         = "MODERN"
  min_tls_version = "TLS_1_2"

  depends_on = [google_project_service.api]
}

resource "google_compute_target_https_proxy" "ward" {
  project         = var.project_id
  name            = var.name
  url_map         = google_compute_url_map.ward.id
  ssl_policy      = google_compute_ssl_policy.ward.id
  certificate_map = "//certificatemanager.googleapis.com/${google_certificate_manager_certificate_map.ward.id}"

  depends_on = [google_certificate_manager_certificate_map_entry.ward]
}

# No rule listens on port 80: a client would send its token in clear text before a redirect.
resource "google_compute_global_forwarding_rule" "ward" {
  project               = var.project_id
  name                  = var.name
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_address            = google_compute_global_address.edge.id
  port_range            = "443"
  target                = google_compute_target_https_proxy.ward.id
}
