resource "google_compute_network" "ward" {
  project                 = var.project_id
  name                    = var.name
  auto_create_subnetworks = false

  depends_on = [google_project_service.api]
}

resource "google_compute_subnetwork" "ward" {
  project                  = var.project_id
  name                     = var.name
  region                   = var.region
  network                  = google_compute_network.ward.id
  ip_cidr_range            = "10.20.0.0/24"
  private_ip_google_access = true
}

resource "google_compute_router" "ward" {
  project = var.project_id
  name    = var.name
  region  = var.region
  network = google_compute_network.ward.id
}

# A fixed address, so that motte can give this server a higher request limit and the edge can let the runner in.
resource "google_compute_address" "nat" {
  project = var.project_id
  name    = "${var.name}-nat"
  region  = var.region

  depends_on = [google_project_service.api]
}

resource "google_compute_router_nat" "ward" {
  project                            = var.project_id
  name                               = var.name
  region                             = var.region
  router                             = google_compute_router.ward.name
  nat_ip_allocate_option             = "MANUAL_ONLY"
  nat_ips                            = [google_compute_address.nat.self_link]
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"

  log_config {
    enable = true
    filter = "ERRORS_ONLY"
  }
}

# The load balancer and its health checks reach the server from these ranges of Google. No rule opens SSH, and none lets the
# runner reach the server inside the network.
resource "google_compute_firewall" "load_balancer" {
  project                 = var.project_id
  name                    = "${var.name}-load-balancer"
  network                 = google_compute_network.ward.id
  direction               = "INGRESS"
  source_ranges           = ["35.191.0.0/16", "130.211.0.0/22"]
  target_service_accounts = [google_service_account.server.email]

  allow {
    protocol = "tcp"
    ports    = ["8080"]
  }
}
