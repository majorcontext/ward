output "url" {
  value       = local.url
  description = "Public URL of ward, the value of WARD_URL of a caller."
}

output "dns_records" {
  value = [
    {
      name = "${var.hostname}."
      type = "A"
      data = google_compute_global_address.edge.address
    },
    {
      name = google_certificate_manager_dns_authorization.ward.dns_resource_record[0].name
      type = google_certificate_manager_dns_authorization.ward.dns_resource_record[0].type
      data = google_certificate_manager_dns_authorization.ward.dns_resource_record[0].data
    },
  ]
  description = "DNS records to add. The second one proves the domain to the certificate authority and must stay."
}

output "nat_address" {
  value       = google_compute_address.nat.address
  description = "Address that the server and the runner send from. Give it to peer_source_ranges of the motte module."
}

output "secrets" {
  value       = { for name, secret in google_secret_manager_secret.server : name => secret.secret_id }
  description = "Empty secrets that a person fills."
}

output "server_service_account" {
  value       = google_service_account.server.email
  description = "Service account of the server."
}

output "runner" {
  value       = google_compute_instance.runner.name
  description = "VM of the runner. It publishes its public key as the guest attribute ward/public-key."
}

output "state_disk" {
  value       = google_compute_disk.state.name
  description = "Disk of the state file and the clones."
}
