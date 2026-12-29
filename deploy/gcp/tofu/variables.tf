variable "project_id" {
  type        = string
  description = "ID of the Google Cloud project. Every resource of the module is in it. The project of motte is the usual one."
}

variable "region" {
  type        = string
  default     = "us-east1"
  description = "Region of the server, the runner and the snapshots."
}

variable "zone" {
  type        = string
  default     = "us-east1-b"
  description = "Zone of the server and the runner. It belongs to region, and it must offer the machine type of the runner."
}

variable "name" {
  type        = string
  default     = "ward"
  description = "Prefix of the resource names. It must differ from the one of motte in the same project."

  validation {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$", var.name))
    error_message = "name must be 1 to 20 lowercase letters, digits and inner hyphens, and start with a letter."
  }
}

variable "hostname" {
  type        = string
  description = "Public hostname, for example ward.example.com."
}

variable "ward_image" {
  type        = string
  description = "Container image of ward with its digest, for example ghcr.io/majorcontext/ward@sha256:DIGEST. The runner takes its program from the same image."

  validation {
    condition     = can(regex("^[^@ ]+@sha256:[0-9a-f]{64}$", var.ward_image))
    error_message = "ward_image must name the image by digest: NAME@sha256:DIGEST."
  }
}

variable "motte_url" {
  type        = string
  description = "Public URL of motte, for example https://motte.example.com."

  validation {
    condition     = can(regex("^https://[^/ ]+$", var.motte_url))
    error_message = "motte_url must be an https URL with no path."
  }
}

variable "motte_kid" {
  type        = string
  description = "kid of the key that ward signs its motte grants with, as MOTTE_TRUSTED_KEYS of motte names it."
}

variable "trusted_keys" {
  type = list(object({
    kid    = string
    key    = string
    scopes = list(string)
  }))
  description = "Public keys of the callers, the value of WARD_TRUSTED_KEYS. They are no secret. The module adds the key of the runner itself."

  validation {
    condition     = length(var.trusted_keys) > 0
    error_message = "ward does not start without a trusted key."
  }
}

variable "check_image" {
  type        = string
  description = "Container image in which the checks run, with its digest. The runner has no account, so the registry must be public. Its text is the env of each result, so a new image runs each check again."

  validation {
    condition     = can(regex("^[^@ ]+@sha256:[0-9a-f]{64}$", var.check_image))
    error_message = "check_image must name the image by digest: NAME@sha256:DIGEST."
  }
}

variable "repositories" {
  type        = list(string)
  description = "Repositories whose checks the runner runs, for example [\"native:widgets\"]."

  validation {
    condition     = length(var.repositories) == length(distinct(var.repositories))
    error_message = "A repository repeats."
  }
}

variable "egress_checks" {
  type        = map(list(string))
  default     = {}
  description = "Checks that may have \"egress\": true, as a map from a repository to the names of its checks. Every other check has no network."

  validation {
    condition     = alltrue([for repo, checks in var.egress_checks : contains(var.repositories, repo) && length(checks) > 0 && alltrue([for c in checks : can(regex("^[a-z0-9-]{1,40}$", c))])])
    error_message = "egress_checks takes repositories of the input repositories, each with at least one name of a check."
  }
}

variable "egress_hosts" {
  type        = list(string)
  default     = []
  description = "Exact host names that the checks of egress_checks reach over TLS on port 443, for example [\"proxy.golang.org\", \"sum.golang.org\"]."

  validation {
    condition     = alltrue([for h in var.egress_hosts : can(regex("^([a-z0-9]([a-z0-9-]*[a-z0-9])?\\.)+[a-z]([a-z0-9-]*[a-z0-9])?$", h))])
    error_message = "egress_hosts takes full host names in lower case: no address, no port and no pattern."
  }

  validation {
    condition     = (length(var.egress_hosts) == 0) == (length(var.egress_checks) == 0)
    error_message = "Set egress_hosts and egress_checks together, or neither."
  }
}

variable "runner_public_key" {
  type        = string
  default     = null
  description = "Public key that the runner made at its first start. Until it is set, the server trusts no runner and starts none."

  validation {
    condition     = var.runner_public_key == null || (length(var.runner_public_key) == 2604 && can(regex("^[A-Za-z0-9+/]+=$", var.runner_public_key)))
    error_message = "runner_public_key must be the base64 text of an ML-DSA-65 public key: 2604 characters."
  }
}

variable "mirrors" {
  type        = any
  default     = []
  description = "The value of WARD_MIRRORS. A credential_file or key_file is /secrets/NAME, with NAME in secret_names."
}

variable "secret_names" {
  type        = list(string)
  default     = []
  description = "Names of more secrets of the server. The module makes each one empty, and the server reads it from the file /secrets/NAME."

  validation {
    condition     = alltrue([for n in var.secret_names : can(regex("^[a-z][a-z0-9-]{0,40}$", n)) && !contains(["motte-key", "backup-key"], n)])
    error_message = "A name takes lowercase letters, digits and hyphens, and motte-key and backup-key belong to the module."
  }
}

variable "environment" {
  type        = map(string)
  default     = {}
  description = "More WARD_ settings of the server. The values are in the state and in the metadata of the VM, so they must hold no secret."

  validation {
    condition = alltrue([for k, v in var.environment :
      can(regex("^(WARD|OTEL)_[A-Z0-9_]+$", k)) && !startswith(k, "WARD_RUNNER_") && !strcontains(v, "\n") && !contains([
        "WARD_LISTEN", "WARD_DATA_DIR", "WARD_STATE_FILE", "WARD_MOTTE_URL", "WARD_MOTTE_KID", "WARD_MOTTE_KEY_FILE", "WARD_PUBLIC_URL",
        "WARD_HOOK_SECRET_FILE", "WARD_TRUSTED_KEYS", "WARD_AUDIENCE", "WARD_MIRRORS", "WARD_MIRROR_EVENTS", "WARD_RUNNERS", "WARD_CLONE_DISK_BUDGET",
        "WARD_TLS_CERT", "WARD_TLS_KEY", "WARD_TOKEN",
      ], k)
    ])
    error_message = "environment takes WARD_ and OTEL_ names on one line, and no name that the module sets or that holds a secret."
  }
}

variable "server_running" {
  type        = bool
  default     = true
  description = "false stops the server. The state stays."
}

variable "machine_type" {
  type        = string
  default     = "e2-small"
  description = "Machine type of the server, amd64."
}

variable "state_disk_size_gb" {
  type        = number
  default     = 20
  description = "Disk of the state file and the clones, in GB. It can grow and never shrink. Half of it is the budget of the clones."

  validation {
    condition     = var.state_disk_size_gb >= 10
    error_message = "state_disk_size_gb must be at least 10."
  }
}

variable "cos_image_family" {
  type        = string
  default     = "cos-133-lts"
  description = "Container-Optimized OS family of the server. Each new VM starts from the newest image of the family."
}

variable "rollout" {
  type        = string
  default     = "1"
  description = "Any text. A change replaces the VM of the server, and so installs the newest image of cos_image_family."
}

variable "runner_machine_type" {
  type        = string
  default     = "n2-standard-4"
  description = "Machine type of the runner, amd64. It must support nested virtualization: E2 and most AMD types do not."
}

variable "runner_disk_size_gb" {
  type        = number
  default     = 70
  description = "Disk of the runner in GB: the system, the images, and one checkout and one cache for each check that runs. It can grow and never shrink."

  validation {
    condition     = var.runner_disk_size_gb >= 40
    error_message = "runner_disk_size_gb must be at least 40."
  }
}

variable "runner_concurrency" {
  type        = number
  default     = 1
  description = "Most checks at one time."
}

variable "runner_check_memory" {
  type        = string
  default     = "12g"
  description = "Memory limit of one check, as the container engine writes it. runner_concurrency times this must fit in the machine."

  validation {
    condition     = can(regex("^[1-9][0-9]*[mg]$", var.runner_check_memory))
    error_message = "runner_check_memory must be a number with the unit m or g."
  }
}

variable "runner_check_disk_gb" {
  type        = number
  default     = 20
  description = "Most GiB that the checkout and the cache of one check may use. runner_concurrency times this, the system and the images must fit in runner_disk_size_gb."

  validation {
    condition     = var.runner_check_disk_gb >= 1 && floor(var.runner_check_disk_gb) == var.runner_check_disk_gb
    error_message = "runner_check_disk_gb must be a positive whole number."
  }
}

variable "runner_cache_from_image" {
  type        = bool
  default     = false
  description = "Start the cache of each check as a copy of /cache in check_image. The image must hold that directory."
}

variable "runner_max_run_seconds" {
  type        = number
  default     = 14400
  description = "Google stops the runner after this time, also when it hangs. Longer than the longest land, and shorter than 6 hours."

  validation {
    condition     = var.runner_max_run_seconds >= 5400 && var.runner_max_run_seconds < 21600
    error_message = "runner_max_run_seconds must be at least 5400, one check of the longest time with its start, and less than 21600."
  }
}

variable "runner_rollout" {
  type        = string
  default     = "1"
  description = "Any text. After a change, the next start of the runner updates its system and deletes its old images."
}

variable "runner_generation" {
  type        = string
  default     = null
  description = "A text such as a month. A new text replaces the VM of the runner and its disk; null changes nothing. After it the runner has a new key: set runner_public_key again."

  validation {
    condition     = var.runner_generation == null || can(regex("^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$", var.runner_generation))
    error_message = "runner_generation must be 1 to 40 characters of a-z, 0-9 and -, with no - at an end."
  }
}

variable "runsc" {
  type = object({
    version = string
    sha512  = string
  })
  default = {
    version = "20261214.0"
    sha512  = "d35b77097cb495e00b506532a66fd0459563cf20aee32df660eed4c51da48f4f39af2551b30cdca0d4e68c51c421ea78a92da22d6e6d4655d756887df9298181"
  }
  description = "Release of gVisor, and the SHA-512 of its gvisor.tar.bz2 for x86_64."

  validation {
    condition     = can(regex("^[0-9.]+$", var.runsc.version)) && can(regex("^[0-9a-f]{128}$", var.runsc.sha512))
    error_message = "runsc needs a version such as 20261214.0 and 128 hexadecimal digits."
  }
}

variable "deletion_protection" {
  type        = bool
  default     = true
  description = "Refuse to delete the disk of the state and the bucket of the backups. Set it to false, and apply, only before you delete a test."
}

variable "allowed_source_ranges" {
  type        = list(string)
  default     = ["*"]
  description = "Address ranges that reach the server. The default is every address. The runner is always in. With a mirror, motte must be in too."

  validation {
    condition     = length(var.allowed_source_ranges) > 0
    error_message = "allowed_source_ranges needs at least one range."
  }
}

variable "request_log_sample_rate" {
  type        = number
  default     = 1
  description = "Part of the requests that the log of the load balancer holds, above 0 and at most 1. A lower rate also loses requests that the edge denied."

  validation {
    condition     = var.request_log_sample_rate > 0 && var.request_log_sample_rate <= 1
    error_message = "request_log_sample_rate must be above 0 and at most 1. The provider does not send 0, so Google would log each request."
  }
}

variable "requests_per_minute" {
  type        = number
  default     = 1200
  description = "Most requests of one address in a minute."
}

variable "backup" {
  type = object({
    endpoint = string
    bucket   = string
    region   = optional(string, "auto")
    prefix   = optional(string, "ward")
    time     = optional(string, "03:47")
  })
  default     = null
  description = "S3-compatible bucket outside Google for the backups: the https endpoint, the bucket, its region, a key prefix, and the time of day in UTC. With null, the backups go to a bucket in the project, and the loss of the project loses them too."

  validation {
    condition     = var.backup == null ? true : startswith(var.backup.endpoint, "https://")
    error_message = "backup.endpoint must be an https URL."
  }

  validation {
    condition     = var.backup == null ? true : can(regex("^([01][0-9]|2[0-3]):[0-5][0-9]$", var.backup.time))
    error_message = "backup.time must be HH:MM."
  }

  validation {
    condition     = var.backup == null ? true : can(regex("^[A-Za-z0-9._-]+$", var.backup.bucket)) && can(regex("^[A-Za-z0-9._/-]+$", var.backup.prefix))
    error_message = "backup.bucket and backup.prefix take letters, digits, dots, underscores and hyphens, and prefix also slashes."
  }
}

variable "backup_retention_days" {
  type        = number
  default     = 14
  description = "Google deletes a backup in the bucket of the project after this number of days. Without effect when backup is set."

  validation {
    condition     = var.backup_retention_days >= 7 && var.backup_retention_days <= 365 && floor(var.backup_retention_days) == var.backup_retention_days
    error_message = "backup_retention_days must be a whole number from 7 to 365."
  }
}

variable "restore_backup" {
  type        = string
  default     = null
  description = "Stamp of a complete backup, for example 20260102T034700Z. The next start of the server puts it in the place of its state, once. It needs an earlier apply with recovery_source_ranges."

  validation {
    condition     = var.restore_backup == null || can(regex("^[0-9]{8}T[0-9]{6}Z$", var.restore_backup))
    error_message = "restore_backup must be a stamp such as 20260102T034700Z."
  }
}

variable "recovery_source_ranges" {
  type        = list(string)
  default     = []
  description = "Addresses of the operators in a recovery. When it is set, nobody else reaches the API, allowed_source_ranges has no effect, and the server starts no runner."

  validation {
    condition     = alltrue([for r in var.recovery_source_ranges : can(cidrhost(r, 0)) && can(regex("^[0-9.]+/(2[4-9]|3[0-2])$|^[23][0-9a-fA-F]{3}:[0-9a-fA-F:]*/(6[4-9]|[7-9][0-9]|1[0-9][0-9])$", r))])
    error_message = "recovery_source_ranges takes small ranges only: IPv4 of /24 to /32, or public IPv6 of /64 to /128."
  }
}

variable "rclone_image" {
  type        = string
  default     = "docker.io/rclone/rclone:1.76.1@sha256:62dae32d3bf7a5d665b6bdb184ae8a154f94a4ef3481de0172d9f25768166134"
  description = "Container image that uploads the backup, with its digest."

  validation {
    condition     = can(regex("@sha256:[0-9a-f]{64}$", var.rclone_image))
    error_message = "rclone_image must name the image by digest."
  }
}

variable "python_image" {
  type        = string
  default     = "docker.io/library/python:3.13-alpine@sha256:2dafa4c95926379dcc636436837cce19e084c7c42cf65f141e011529febca06e"
  description = "Container image that copies the state file with the backup function of SQLite, with its digest."

  validation {
    condition     = can(regex("@sha256:[0-9a-f]{64}$", var.python_image))
    error_message = "python_image must name the image by digest."
  }
}

variable "notification_channels" {
  type        = list(string)
  default     = []
  description = "Names of the Cloud Monitoring notification channels that get the alerts: projects/PROJECT_ID/notificationChannels/ID."
}
