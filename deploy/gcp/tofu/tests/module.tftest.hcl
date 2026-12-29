mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      email  = "example@example-project.iam.gserviceaccount.com"
      member = "serviceAccount:example@example-project.iam.gserviceaccount.com"
    }
  }

  mock_resource "google_compute_network" {
    defaults = {
      id = "projects/example-project/global/networks/ward"
    }
  }

  mock_resource "google_compute_address" {
    defaults = {
      address = "192.0.2.1"
    }
  }

  mock_resource "google_certificate_manager_dns_authorization" {
    defaults = {
      dns_resource_record = [{ name = "_acme-challenge.ward.example.com.", type = "CNAME", data = "1.authorize.example.com." }]
    }
  }
}

variables {
  project_id        = "example-project"
  hostname          = "ward.example.com"
  ward_image        = "ghcr.io/majorcontext/ward@sha256:0000000000000000000000000000000000000000000000000000000000000000"
  check_image       = "docker.io/library/golang@sha256:1111111111111111111111111111111111111111111111111111111111111111"
  motte_url         = "https://motte.example.com"
  motte_kid         = "ward"
  trusted_keys      = [{ kid = "example", key = "AAAA", scopes = ["operator", "read", "land"] }]
  repositories      = ["native:widgets"]
  runner_public_key = format("%02603d=", 0)
  backup            = { endpoint = "https://s3.example.com", bucket = "example-backup" }
}

run "defaults" {
  command = apply

  assert {
    condition     = { for r in google_compute_security_policy.edge.rule : tostring(r.priority) => r.action } == { "1000" = "throttle", "2147483647" = "deny(404)" }
    error_message = "The edge must pass one list of paths and deny the rest."
  }

  assert {
    condition     = [for r in google_compute_security_policy.edge.rule : r.match[0].expr[0].expression if r.priority == 1000] == ["(request.path.startsWith('/v1/') || request.path == '/ready')"]
    error_message = "Only the API and /ready may pass."
  }

  assert {
    condition = alltrue([
      length(google_compute_instance.runner.service_account) == 0,
      length(google_compute_instance.runner.network_interface[0].access_config) == 0,
      length(google_compute_instance.server.network_interface[0].access_config) == 0,
    ])
    error_message = "The runner must have no account, and no VM may have a public address."
  }

  assert {
    condition = [for s in google_compute_instance.runner.scheduling : [s.provisioning_model, s.instance_termination_action, s.automatic_restart, s.max_run_duration[0].seconds]] == [
      ["STANDARD", "STOP", false, 14400],
    ]
    error_message = "Google must stop the runner after the limit, and must not start it again by itself."
  }

  assert {
    condition     = google_project_iam_custom_role.start_runner.permissions == toset(["compute.instances.get", "compute.instances.start"]) && google_compute_instance_iam_member.start_runner.instance_name == "ward-runner"
    error_message = "The server may only read and start the runner."
  }

  assert {
    condition     = google_project_iam_member.server_logs.role == "roles/logging.logWriter" && alltrue([for m in google_secret_manager_secret_iam_member.server : m.role == "roles/secretmanager.secretAccessor"])
    error_message = "The server account has a role that it does not need."
  }

  assert {
    condition     = keys(google_secret_manager_secret.server) == ["backup-key", "motte-key"] && google_compute_disk.state.deletion_policy == "PREVENT"
    error_message = "The module makes one empty secret for each key, and protects the state."
  }

  assert {
    condition = alltrue([for line in [
      "WARD_RUNNERS=[{\"env\":\"${var.check_image}\",\"kids\":[\"ward-runner\"],\"repo\":\"native:widgets\"}]",
      "WARD_MOTTE_KEY_FILE=/secrets/motte-key",
      "WARD_CLONE_DISK_BUDGET=10737418240",
      ] : contains(split("\n", one([for f in yamldecode(google_compute_instance.server.metadata["user-data"]).write_files : f.content if f.path == "/etc/ward/environment"])), line)
    ])
    error_message = "The settings of the server are wrong."
  }

  assert {
    condition     = contains(split("\n", local.server_files["/etc/ward/module.env"]), "RUNNER=ward-runner") && length(jsondecode(local.server_environment.WARD_TRUSTED_KEYS)) == 2
    error_message = "With its key, the server must trust the runner and start it."
  }

  assert {
    condition     = keys(google_monitoring_alert_policy.event) == ["backup_fresh", "check_waits", "count_read"] && !strcontains(local.server_files["/etc/ward/environment"], "WARD_MIRROR")
    error_message = "Without a mirror no age exists, so its alert would always fire."
  }
}

run "gives_no_check_a_network" {
  command = plan

  assert {
    condition     = contains(split("\n", google_compute_instance.runner.metadata["ward-module-env"]), "EGRESS_HOSTS=''") && contains(split("\n", google_compute_instance.runner.metadata["ward-module-env"]), "CHECK_DISK=20") && !strcontains(local.server_environment.WARD_RUNNERS, "egress")
    error_message = "Without the two inputs no check may reach a host."
  }
}

run "lets_the_named_checks_reach_the_listed_hosts" {
  command = plan

  variables {
    repositories  = ["native:widgets", "native:gears"]
    egress_checks = { "native:widgets" = ["test", "lint"] }
    egress_hosts  = ["proxy.example.com", "sums.example.com"]
  }

  assert {
    condition     = [for r in jsondecode(local.server_environment.WARD_RUNNERS) : [r.repo, try(r.egress_checks, null)]] == [["native:widgets", ["test", "lint"]], ["native:gears", null]]
    error_message = "Only the named checks of the named repository may have egress."
  }

  assert {
    condition     = contains(split("\n", google_compute_instance.runner.metadata["ward-module-env"]), "EGRESS_HOSTS='proxy.example.com sums.example.com'")
    error_message = "The runner must get the listed hosts."
  }
}

run "refuses_egress_for_an_unknown_repository" {
  command = plan

  variables {
    egress_checks = { "native:other" = ["test"] }
    egress_hosts  = ["proxy.example.com"]
  }

  expect_failures = [var.egress_checks]
}

run "refuses_egress_to_an_address" {
  command = plan

  variables {
    egress_checks = { "native:widgets" = ["test"] }
    egress_hosts  = ["proxy.example.com", "169.254.169.254"]
  }

  expect_failures = [var.egress_hosts]
}

run "refuses_a_pattern_of_hosts" {
  command = plan

  variables {
    egress_checks = { "native:widgets" = ["test"] }
    egress_hosts  = ["*.example.com"]
  }

  expect_failures = [var.egress_hosts]
}

run "refuses_hosts_without_a_check" {
  command = plan

  variables {
    egress_hosts = ["proxy.example.com"]
  }

  expect_failures = [var.egress_hosts]
}

run "an_outside_backup_stays_as_it_is" {
  command = plan

  assert {
    condition     = length(google_storage_bucket.backup) + length(google_storage_bucket_iam_member.backup) == 0 && !contains(keys(google_project_service.api), "storage.googleapis.com")
    error_message = "With the outside bucket, the module must make no bucket."
  }

  assert {
    condition = alltrue([
      !contains(keys(local.server_files), "/etc/ward/inside.sh"),
      !strcontains(local.server_files["/etc/ward/module.env"], "LIB="),
      contains(split("\n", local.server_files["/etc/ward/module.env"]), "OUTSIDE=outside:example-backup/ward"),
      contains(split("\n", local.server_files["/etc/ward/rclone.env"]), "RCLONE_CONFIG_OUTSIDE_TYPE=s3"),
    ])
    error_message = "A change of these files replaces the server of each deployment that has an outside bucket."
  }
}

run "backs_up_to_a_bucket_in_the_project" {
  command = apply

  variables {
    backup                = null
    backup_retention_days = 30
  }

  assert {
    condition = [for b in google_storage_bucket.backup : [
      b.name, b.location, b.uniform_bucket_level_access, b.public_access_prevention, b.force_destroy, b.deletion_policy,
      b.soft_delete_policy[0].retention_duration_seconds, [for r in b.lifecycle_rule : [one(r.action).type, one(r.condition).age]],
    ]] == [["example-project-ward-backup", "us-east1", true, "enforced", false, "PREVENT", 604800, [["Delete", 30]]]]
    error_message = "The bucket must be private and protected, and must delete only old copies."
  }

  assert {
    condition = { for m in google_storage_bucket_iam_member.backup : m.role => [m.bucket, m.member] } == {
      for role in ["roles/storage.objectCreator", "roles/storage.objectViewer"] : role => ["example-project-ward-backup", google_service_account.server.member]
    }
    error_message = "The server may make and read copies, and may not delete or replace one."
  }

  assert {
    condition     = keys(google_secret_manager_secret.server) == ["motte-key"] && google_project_iam_member.server_logs.role == "roles/logging.logWriter"
    error_message = "The bucket in the project needs no key and no role on the project."
  }

  assert {
    condition = alltrue([
      contains(keys(local.server_files), "/etc/ward/inside.sh"),
      contains(split("\n", local.server_files["/etc/ward/module.env"]), "LIB=/etc/ward/inside.sh"),
      contains(split("\n", local.server_files["/etc/ward/module.env"]), "OUTSIDE=outside:example-project-ward-backup/ward"),
      contains(split("\n", local.server_files["/etc/ward/rclone.env"]), "RCLONE_CONFIG_OUTSIDE_TYPE=google cloud storage"),
      strcontains(local.server_files["/etc/systemd/system/ward-backup.timer"], "OnCalendar=*-*-* 03:47:00 UTC"),
    ])
    error_message = "The server must copy its state to the bucket in the project each day."
  }
}

run "deletes_the_copies_only_without_protection" {
  command = plan

  variables {
    backup              = null
    deletion_protection = false
  }

  assert {
    condition     = [for b in google_storage_bucket.backup : [b.force_destroy, b.deletion_policy]] == [[true, "DELETE"]]
    error_message = "A test without protection must go away with its copies."
  }
}

run "without_the_key_of_the_runner" {
  command = plan

  variables {
    runner_public_key = null
  }

  assert {
    condition     = contains(split("\n", local.server_files["/etc/ward/module.env"]), "RUNNER=") && length(jsondecode(local.server_environment.WARD_TRUSTED_KEYS)) == 1
    error_message = "Without its key, the server must not trust the runner and must not start it."
  }
}

run "limits_the_addresses" {
  command = apply

  variables {
    allowed_source_ranges = [for i in range(4) : "198.51.100.${i}/32"]
  }

  assert {
    condition = [for r in google_compute_security_policy.edge.rule : length(regexall("inIpRange", r.match[0].expr[0].expression)) if r.action == "throttle"] == [0, 4, 1] && anytrue([
      for r in google_compute_security_policy.edge.rule : strcontains(r.match[0].expr[0].expression, "'192.0.2.1/32'") if r.action == "throttle"
    ])
    error_message = "A rule takes at most 4 ranges, and the address of the runner is always in."
  }

  assert {
    condition     = [for r in google_compute_security_policy.edge.rule : r.match[0].expr[0].expression if r.priority == 1000] == ["request.path == '/ready'"]
    error_message = "The uptime check must reach /ready, and nothing else."
  }
}

run "closes_the_edge_for_a_recovery" {
  command = apply

  variables {
    recovery_source_ranges = ["203.0.113.7/32"]
  }

  assert {
    condition = [for r in google_compute_security_policy.edge.rule : r.match[0].expr[0].expression if r.action == "throttle"] == [
      "request.path == '/ready'", "request.path.startsWith('/v1/') && (inIpRange(origin.ip, '203.0.113.7/32'))",
    ]
    error_message = "In a recovery only the operators may reach the API."
  }

  assert {
    condition     = contains(split("\n", local.server_files["/etc/ward/module.env"]), "RUNNER=")
    error_message = "In a recovery the server must start no runner."
  }
}

run "refuses_a_restore_with_an_open_edge" {
  command = plan

  variables {
    restore_backup = "20260102T034700Z"
  }

  expect_failures = [google_compute_instance.server]
}

run "refuses_a_restore_with_the_edge_of_another_operator" {
  command = plan

  variables {
    recovery_source_ranges = ["203.0.113.7/32"]
    restore_backup         = "20260102T034700Z"
  }

  override_data {
    target = data.google_compute_security_policy.live
    values = {
      rule = [
        { priority = 1000, action = "throttle", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path == '/ready'" }] }] },
        { priority = 1001, action = "throttle", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path.startsWith('/v1/') && (inIpRange(origin.ip, '203.0.113.8/32'))" }] }] },
        { priority = 2147483647, action = "deny(404)", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [{ src_ip_ranges = ["*"] }], versioned_expr = "SRC_IPS_V1", expr = [] }] },
      ]
    }
  }

  expect_failures = [google_compute_instance.server]
}

run "refuses_a_restore_with_one_more_rule" {
  command = plan

  variables {
    recovery_source_ranges = ["203.0.113.7/32"]
    restore_backup         = "20260102T034700Z"
  }

  override_data {
    target = data.google_compute_security_policy.live
    values = {
      rule = [
        { priority = 1000, action = "throttle", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path == '/ready'" }] }] },
        { priority = 1001, action = "throttle", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path.startsWith('/v1/') && (inIpRange(origin.ip, '203.0.113.7/32'))" }] }] },
        { priority = 1002, action = "allow", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path.startsWith('/v1/')" }] }] },
        { priority = 2147483647, action = "deny(404)", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [{ src_ip_ranges = ["*"] }], versioned_expr = "SRC_IPS_V1", expr = [] }] },
      ]
    }
  }

  expect_failures = [google_compute_instance.server]
}

run "restores_behind_the_closed_edge" {
  command = plan

  variables {
    recovery_source_ranges = ["203.0.113.7/32"]
    restore_backup         = "20260102T034700Z"
  }

  override_data {
    target = data.google_compute_security_policy.live
    values = {
      rule = [
        { priority = 1000, action = "throttle", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path == '/ready'" }] }] },
        { priority = 1001, action = "throttle", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [], versioned_expr = "", expr = [{ expression = "request.path.startsWith('/v1/') && (inIpRange(origin.ip, '203.0.113.7/32'))" }] }] },
        { priority = 2147483647, action = "deny(404)", description = "", header_action = [], preconfigured_waf_config = [], preview = false, rate_limit_options = [], redirect_options = [], match = [{ expr_options = [], config = [{ src_ip_ranges = ["*"] }], versioned_expr = "SRC_IPS_V1", expr = [] }] },
      ]
    }
  }

  assert {
    condition     = contains(split("\n", local.server_files["/etc/ward/module.env"]), "RESTORE=20260102T034700Z")
    error_message = "The server must restore the backup."
  }
}

run "refuses_a_recovery_from_the_address_of_the_runner" {
  command = plan

  variables {
    recovery_source_ranges = ["192.0.2.0/24"]
  }

  expect_failures = [google_compute_security_policy.edge]
}

run "refuses_large_ranges_in_a_recovery" {
  command = plan

  variables {
    recovery_source_ranges = ["0.0.0.0/1", "128.0.0.0/1"]
  }

  expect_failures = [var.recovery_source_ranges]
}

run "mirrors_poll_and_have_alerts" {
  command = plan

  variables {
    mirrors      = [{ name = "widgets", repo = "native:widgets", remote = "https://git.example.com/widgets.git", refs = ["main"] }]
    secret_names = ["forge-key"]
  }

  assert {
    condition     = keys(google_secret_manager_secret.server) == ["backup-key", "forge-key", "motte-key"] && contains(split("\n", local.server_files["/etc/ward/module.env"]), "SECRET_NAMES=\"forge-key motte-key\"")
    error_message = "The server must read each secret, but not the key of the backup."
  }

  assert {
    condition     = contains(split("\n", local.server_files["/etc/ward/environment"]), "WARD_MIRROR_EVENTS=poll") && !strcontains(local.server_files["/etc/ward/environment"], "WARD_PUBLIC_URL") && !strcontains(local.server_files["/etc/ward/environment"], "WARD_HOOK_SECRET_FILE")
    error_message = "A mirror must poll motte, and motte must not call ward."
  }

  assert {
    condition     = alltrue([for e in ["events_read", "mirror_fresh"] : contains(keys(google_logging_metric.event), e) && strcontains(google_monitoring_alert_policy.event[e].conditions[0].condition_prometheus_query_language[0].query, "[5m])) or vector(0)) < 1")])
    error_message = "Each age of the mirrors must have an alert that also fires when nothing arrives."
  }
}

run "the_name_of_the_old_hook_secret_keeps_it" {
  command = plan

  variables {
    mirrors      = [{ name = "widgets", repo = "native:widgets", remote = "https://git.example.com/widgets.git", refs = ["main"] }]
    secret_names = ["hook-secret"]
  }

  assert {
    condition     = google_secret_manager_secret.server["hook-secret"].secret_id == "ward-hook-secret"
    error_message = "secret_names must keep the hook secret of an earlier module at its address and with its name."
  }
}

run "stopped" {
  command = plan

  variables {
    server_running = false
  }

  assert {
    condition     = google_compute_instance.server.desired_status == "TERMINATED"
    error_message = "server_running = false must stop the server."
  }
}

run "logs_each_request_and_keeps_the_runner" {
  command = plan

  assert {
    condition     = google_compute_backend_service.ward.log_config[0].sample_rate == 1
    error_message = "Without the input the log must hold each request."
  }

  assert {
    condition     = var.runner_generation == null
    error_message = "Without the input the VM of the runner must stay."
  }
}

run "samples_the_log_and_renews_the_runner" {
  command = plan

  variables {
    request_log_sample_rate = 0.1
    runner_generation       = "2026-12"
  }

  assert {
    condition     = google_compute_backend_service.ward.log_config[0].sample_rate == 0.1 && google_compute_instance.runner.boot_disk[0].device_name == "runner-2026-12"
    error_message = "The two inputs must reach the load balancer and the disk of the runner."
  }
}

run "refuses_bad_values" {
  command = plan

  variables {
    ward_image             = "ghcr.io/majorcontext/ward:latest"
    runner_public_key      = "AAAA"
    runner_max_run_seconds = 21600
    environment            = { WARD_TOKEN = "example" }
    secret_names           = ["backup-key"]
    recovery_source_ranges = ["::ffff:0:0/96"]
    backup                 = { endpoint = "http://s3.example.com", bucket = "example-backup" }
    backup_retention_days  = 7.5

    request_log_sample_rate = 0
    runner_generation       = "A b"
    runner_check_disk_gb    = 0.5
  }

  expect_failures = [var.ward_image, var.runner_public_key, var.runner_max_run_seconds, var.environment, var.secret_names, var.recovery_source_ranges, var.backup, var.backup_retention_days, var.request_log_sample_rate, var.runner_generation, var.runner_check_disk_gb]
}

run "refuses_a_sample_rate_above_one" {
  command = plan

  variables {
    request_log_sample_rate = 2
  }

  expect_failures = [var.request_log_sample_rate]
}

run "refuses_checks_that_the_disk_cannot_hold" {
  command = plan

  variables {
    runner_concurrency = 4
  }

  expect_failures = [google_compute_instance.runner]
}

run "refuses_a_short_retention" {
  command = plan

  variables {
    backup_retention_days = 6
  }

  expect_failures = [var.backup_retention_days]
}
