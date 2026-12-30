# Deploy ward on Google Cloud

The module in `tofu/` runs one ward server and one check runner in one Google Cloud project, which can be the project of motte:

| Part | Service |
|---|---|
| Server | one small Compute Engine VM with Container-Optimized OS, always on, no public address |
| State | a disk of its own for the SQLite file and the clones, with daily snapshots |
| Runner | one VM with Debian 13, gVisor and nested virtualization, stopped most of the time |
| HTTPS | global load balancer with a managed certificate for your domain, and Cloud Armor |
| Backup | daily copy of the state to a bucket in the project, or to an S3-compatible bucket outside Google |
| Alerts | Cloud Monitoring, see [Alerts](#alerts) |

The module makes its own network, NAT and accounts. It has no path to the network, the database, the bucket or the secrets of motte: ward and the runner reach motte only at its public URL. ward itself has no code for a provider (`docs/architecture.md`, section Runner host), so everything that talks to Google is a small script in `tofu/files/`.

**No real project has run this module yet.** See [What is proven](#what-is-proven). Nobody has measured how long a check waits for a stopped runner, so measure it with the first real check before anybody relies on it.

## Before the first apply

These steps need a person:

1. Have a project with a billing account, and the role Owner on it for the apply. Look at the quota for N2 CPUs in the region: the runner needs 4.
2. Have a private bucket for the state of OpenTofu or Terraform, with versioning on. See [State](#state).
3. Decide if you want the backups outside Google. Without `backup` they stay in the project, and there is nothing to prepare. Read first [what that does not cover](#the-bucket-in-the-project). With `backup`, make the outside bucket, its lock and its key. See [The outside bucket](#the-outside-bucket).
4. Make the key that ward signs its motte grants with: `ward keygen --public ward.pub > ward.key`. Add the public key to `trusted_keys` of motte. See [The key of ward at motte](#the-key-of-ward-at-motte).
5. Make a key for each caller in the same way, and give the module the public keys only.
6. Make a notification channel in Cloud Monitoring, and copy its name.

After the first apply:

7. Add the two records of the output `dns_records` to your DNS. The certificate becomes active some time after that.
8. Fill each secret of the output `secrets`, then delete the files. Until `motte-key` has a value, ward does not start; it tries again every 10 seconds.

   ```bash
   gcloud secrets versions add ward-motte-key --project PROJECT_ID --data-file ward.key
   # Only with an outside bucket.
   gcloud secrets versions add ward-backup-key --project PROJECT_ID --data-file BACKUP_KEY_FILE
   ```
9. When motte limits its callers by address, add the output `nat_address` as `ADDRESS/32` to `peer_source_ranges` of the motte module.
10. Read the public key of the runner. The first apply starts the runner once. It installs its programs, makes its key on its own disk, publishes the public part, and stops after 10 minutes without work. No login is necessary:

    ```bash
    gcloud compute instances get-guest-attributes ward-runner --project PROJECT_ID --zone us-east1-b \
      --query-path ward/public-key --format 'value(value)'
    ```

    Read it while the VM runs. When there is no value, start the VM again with `gcloud compute instances start ward-runner --zone us-east1-b --project PROJECT_ID`, wait some minutes and repeat. The serial console shows the setup: `gcloud compute instances get-serial-port-output ward-runner`, with the same project and zone.
11. Set `runner_public_key` and apply. This replaces the server VM. From now on ward trusts the runner and starts it when a check waits.
12. Wait for the first backup, 15 minutes after the start of the server, and restore it once as a test. See [Backup and restore](#backup-and-restore).

A guest attribute has no proof of who wrote it. Every process on the runner VM can write it, and nobody outside the VM can. A check cannot: the rule in [The runner](#the-runner) shuts containers out. Read the key before the first check runs, and do not take a later change of it without a reason that you know.

## The root module

Write a private root module that calls the module of a release:

```hcl
terraform {
  required_version = ">= 1.11.0"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "7.43.0"
    }
  }

  backend "gcs" {
    bucket = "PROJECT_ID-tofu-state"
    prefix = "ward"
  }
}

provider "google" {
  project = "PROJECT_ID"
  region  = "us-east1"
}

module "ward" {
  # A release tag or a full commit.
  source     = "git::https://github.com/majorcontext/ward.git//deploy/gcp/tofu?ref=COMMIT"
  project_id = "PROJECT_ID"
  hostname   = "ward.example.com"
  ward_image = "ghcr.io/majorcontext/ward@sha256:DIGEST"

  motte_url = "https://motte.example.com"
  motte_kid = "ward"

  trusted_keys = [
    { kid = "KEY_ID", key = "PUBLIC_KEY", scopes = ["operator", "read", "land"] },
  ]

  check_image  = "docker.io/library/golang@sha256:DIGEST"
  repositories = ["native:REPOSITORY"]

  # Set it after the first apply.
  # runner_public_key = "PUBLIC_KEY_OF_THE_RUNNER"

  # Without it, the backups stay in the project.
  # backup = {
  #   endpoint = "https://ACCOUNT_ID.r2.cloudflarestorage.com"
  #   bucket   = "example-ward-backup"
  # }

  notification_channels = ["projects/PROJECT_ID/notificationChannels/CHANNEL_ID"]
}

output "ward" {
  value = module.ward
}
```

OpenTofu reads the lock file of the root only. Keep the exact version above, which this repository tests. Run `tofu get`, then `tofu providers lock -platform=linux_amd64 -platform=linux_arm64 -platform=darwin_arm64`, and commit the `.terraform.lock.hcl` that it writes.

**Terraform works too.** This repository tests the module with OpenTofu 1.12.16 and Terraform 1.15.5. Write `terraform` in place of `tofu` in each command here. The two use different registries, so the lock file must come from the tool that you use: `terraform get`, then `terraform providers lock` with the same platforms. Use one tool for one state, and do not change between them.

### Inputs

| Name | Default | Meaning |
|---|---|---|
| `project_id` | required | project of every resource |
| `hostname` | required | public hostname |
| `ward_image` | required | container image, `NAME@sha256:DIGEST`; the runner takes its program from it too |
| `motte_url`, `motte_kid` | required | public URL of motte, and the `kid` of ward's key there |
| `trusted_keys` | required | public keys of the callers; the module adds the key of the runner |
| `check_image` | required | image in which the checks run, by digest, from a public registry |
| `repositories` | required | repositories whose checks the runner runs |
| `backup` | `null` | without it the backups stay in the project, see [The bucket in the project](#the-bucket-in-the-project). Or `endpoint` and `bucket` of the outside bucket; `region` (`auto`), `prefix` (`ward`) and `time` (`03:47`, UTC) |
| `backup_retention_days` | `14` | days until Google deletes a copy in the bucket in the project, 7 to 365; no effect with `backup` |
| `egress_checks`, `egress_hosts` | `{}`, `[]` | checks of each repository that may reach the listed hosts, see [Checks with egress](#checks-with-egress) |
| `runner_public_key` | `null` | key that the runner made; without it no runner is trusted or started |
| `region`, `zone` | `us-east1`, `us-east1-b` | place of both VMs |
| `name` | `ward` | prefix of the resource names |
| `mirrors` | `[]` | `WARD_MIRRORS`; the mirrors ask motte for changes (`WARD_MIRROR_EVENTS=poll`), see [Mirrors](#mirrors) |
| `secret_names` | `[]` | more empty secrets, which ward reads as `/secrets/NAME` |
| `environment` | `{}` | more `WARD_` and `OTEL_` settings; no secret |
| `server_running` | `true` | `false` stops the server and keeps the state |
| `machine_type` | `e2-small` | server |
| `state_disk_size_gb` | `20` | half of it is the budget of the clones |
| `cos_image_family` | `cos-133-lts` | operating system of the server |
| `rollout` | `1` | change it to replace the server VM |
| `restore_backup` | `null` | stamp of a backup that the next start of the server puts back; needs `recovery_source_ranges` |
| `recovery_source_ranges` | `[]` | addresses of the operators in a recovery, IPv4 of /24 or smaller or IPv6 of /64 or smaller; when set, nobody else reaches the API and the server starts no runner |
| `runner_machine_type` | `n2-standard-4` | must support nested virtualization |
| `runner_disk_size_gb` | `70` | system, images, checkouts and caches |
| `runner_concurrency`, `runner_check_memory` | `1`, `12g` | checks at one time, and the memory of each |
| `runner_check_disk_gb` | `20` | most GiB for the checkout and the cache of one check. This times `runner_concurrency`, about 10 GiB for the system, and the images must fit in `runner_disk_size_gb`. The plan fails when the disk has no room for the checks and the system |
| `runner_cache_from_image` | `false` | start the cache of each check as a copy of `/cache` in `check_image`, see [Cache](../../docs/standalone-runner.md#cache) |
| `runner_max_run_seconds` | `14400` | Google stops the runner after this time |
| `runner_rollout` | `1` | change it to update the system of the runner at its next start |
| `runner_generation` | `null` | a new text replaces the VM of the runner and its disk, see [Update](#update). To remove it changes nothing |
| `runsc` | 20261214.0 | release of gVisor and its SHA-512 |
| `deletion_protection` | `true` | protects the disk of the state and the bucket in the project |
| `allowed_source_ranges` | `["*"]` | addresses that reach the server; the runner is always in |
| `requests_per_minute` | `1200` | limit of one address |
| `request_log_sample_rate` | `1` | part of the requests in the log of the load balancer, above 0 and at most 1. A lower rate costs less, and it also loses requests that the edge denied |
| `python_image`, `rclone_image` | pinned | images of the backup, by digest |
| `notification_channels` | `[]` | channels of the alerts |

Both disks can grow and never shrink. After a larger `runner_disk_size_gb`, Debian grows its file system at the next start.

### Outputs

`url`, `dns_records`, `nat_address`, `secrets`, `server_service_account`, `runner` and `state_disk`. None is a secret. `secrets` names `backup-key` only with `backup`. The bucket in the project has no output: its name is `PROJECT_ID-NAME-backup`, with the `name` of the module.

## State

The state of OpenTofu or Terraform holds no private key: the module makes empty secrets, a person fills them, and the runner makes its own key. It does hold the names and addresses of every resource, the public keys and the `environment` map. Someone who can write it can make the next apply replace or delete resources, so keep it in a private, encrypted backend that only the people who apply can read.

## Accounts

| Account | Can do |
|---|---|
| `NAME-server` | write logs; read the secrets of this module; read and start the one runner VM; without `backup`, make and read objects in the bucket in the project, but not replace or delete one |
| runner | none: the VM has no service account |

The right to start the runner is a custom role with `compute.instances.get` and `compute.instances.start`, bound on that VM and not on the project. The only role on the project is `roles/logging.logWriter`. No VM has a public address or an open SSH port.

## The key of ward at motte

ward signs a grant of one minute for each call, with one key. The key needs the scopes `read` and `merge`, also with a mirror. Add `operator` only with a motte that does not take `read` on the two routes below. Add `import` only when a check file has `inputs`, because only then ward writes views into motte.

| Scope | Why |
|---|---|
| `operator` | only with an older motte: reads the home of a repository (`GET /v1/repos/{path}`, only with `WARD_HOMES`), and which refs are protected before it deletes a landed branch (`GET /v1/repos/{repo}/protected-refs`) |
| `read` | reads commits, trees and refs, and the events of the mirrored repositories, and gives a runner its read grant. With a motte that takes it there, also the two routes above |
| `merge` | tries and makes a land, and moves refs |
| `import` | writes the view of a check with `inputs` |

**These scopes hold for every repository of motte.** What a thief of the key can do:

| Scopes | A thief can |
|---|---|
| `read` and `merge` | read all code of each repository whose name they know, move or delete each ref that no fixed pattern of motte names, also a protected one, without a check, and write the name of any person on it |
| also `operator` | list and delete repositories, change the protection of refs, and make user tokens, device keys and subscriptions, which **stay valid after you remove the key of ward** |

So keep the key without `operator`. To take it away: update motte to a release whose `docs/architecture.md` lists `read` for the two routes, update ward, then remove the scope from the key in `trusted_keys` of motte. Before you go back to an older motte or ward, give it back. Without it an older motte or ward keeps each landed branch, and with `WARD_HOMES` it starts no land.

After a theft:

1. Remove the key from `trusted_keys` of motte, and apply there. Make a new one, add a version to the secret `ward-motte-key`, and change `rollout`.
2. When the key had `operator`, list and revoke what the thief may have made: `GET /v1/tokens`, `GET /v1/keys` and the subscriptions of motte. In each case, read `GET /v1/audit`.
3. Compare the refs with a clone, and restore motte from its backup when something is gone.

**A break-in on the server VM** gives this key and every other secret of the module, so also the credentials of the mirrors, the key of the outside bucket or the right to read and add copies in the bucket in the project, and the state with its audit trail. **A break-in on the runner VM**, for example out of a check, gives the key of the runner, the checkouts and caches of the checks that run at that time, and read grants of one minute for the ones with a live lease. With the key of the runner, a thief can also say that a check passed when it did not. **ward keeps a false pass for ever**, because the key of a result holds the environment of the check and not the runner. So after a break-in on the runner VM:

1. Take the scope `merge` away from the key of ward at motte. A land in the state `landing` has passed its checks already, and ward repeats its stored call after each start, so it could still land with a false pass. Without `merge`, motte refuses the call and the land ends with an error.
2. Set `runner_public_key = null` and `check_image` to another digest, in one apply. ward then refuses each request of the old key, and judges each land that is not in the state `landing` without the old passes. Never set the old digest again.
3. Ask `GET /v1/lands?repo=REPO&state=landing` for **every** repository that this ward serves, also for one that you took out of `repositories` since the break-in. Give `merge` back only when each answer is 200 with an empty list, `"items":[]`. A request that fails is not an empty list, so ask again. Without `state`, the answer holds only the newest 100 lands of any state, and an old land in `landing` can be missing from it. Then send the lands again that ended with an error. `GET /v1/lands?repo=REPO&state=failed` lists them, the newest first, and `cursor` gives the next page. First look at the ref: a call that motte did before step 1 has moved it.
4. Delete the VM `ward-runner` and apply. The new one makes a new key.
5. Set the new `runner_public_key` as in the first setup, and apply. Each check runs again when a land needs it.
6. Look at each land that landed since the break-in, because a false pass may have let it in.

The key is in Secret Manager, and in the memory of the server VM and a file that is only there while it runs. The runner never gets it: it gets a read grant of one repository for one minute.

## The edge

- Only `/v1/` and `/ready` pass. Every other path, and every address outside `allowed_source_ranges`, gets 404. `/metrics` needs no token, so it stays inside the VM.
- An address over `requests_per_minute` gets 429, not 404. The runner waits and tries again after a 429. `ward land` does not: it tries again only after a status of 500 or more, so it ends with an error, while the land goes on in ward.
- With limited `allowed_source_ranges`, or in a recovery, the limits hold for `/v1/`. `/ready` stays open for every address, with the same limit of requests, because Google's uptime check comes from many addresses.
- motte never calls ward, also not for a mirror. With a mirror, `/v1/hooks/motte` answers 404.

## Mirrors

With `mirrors`, ward reads the events of each mirrored repository at motte about every 10 seconds, with a `read` grant. So a mirror needs no scope `operator`, no hook secret and no address of motte in `allowed_source_ranges`. `docs/architecture.md`, section Polling, says how ward loses no change.

Two alerts watch the mirrors, see [Alerts](#alerts):

- **events of motte not read** comes 5 to 6 minutes after the last time that every repository was read to its newest event. ward tries a failed read again after at most 72 seconds, so several attempts failed before it.
- **mirror behind** comes when a change waits for 30 minutes. ward tries a failed push again after at most 6 minutes (5, and up to 20 percent more), so a short failure of the remote passes without an alert, and several attempts in a row failed before one.

**A first copy can take more than 30 minutes.** The first reconcile or the seed of a large repository then raises "mirror behind". The alert is right, because the remote does not have the changes yet, and it ends with the copy. Look at `GET /v1/mirrors/NAME`: `seeding` or `pending` without a failure means that it goes on. A mirror in the state `seed_refused` counts as not mirrored, so the alert stays until you repair or remove it.

### From a module whose mirrors had a hook secret

An earlier release of this module used a subscription, and made the secret `ward-hook-secret`. **Without step 2, the update deletes this secret and its versions in the same apply that first starts to ask motte**, and a way back then needs a new one.

1. Make a fresh backup, see [Update](#update), and write down its STAMP, the old `ref` and the old `ward_image`.
2. In one change, set the new `ref` of the module and the new `ward_image`, and add `hook-secret` to `secret_names`. The earlier module refuses this name, so it cannot go in before. The plan must not destroy `google_secret_manager_secret.server["hook-secret"]`. Apply.
3. Wait until the server says that no change waits. Look only at lines that are newer than the apply:

   ```bash
   gcloud logging read 'jsonPayload.event="mirror_fresh" AND logName="projects/PROJECT_ID/logs/ward"' --project PROJECT_ID --limit 5
   ```

   `the oldest change waits for its mirror since 0 seconds` means that ward read the events of every mirrored repository, reconciled each mirror and pushed what differed. While motte refuses the reads, the number grows. A repository that changes all the time shows 0 only between two changes.
4. Delete the subscription at motte, as `docs/architecture.md`, section Change of the event source, says. This needs `operator`.
5. Take `operator` away from the key of ward at motte. Then remove `hook-secret` from `secret_names` and apply. This deletes the secret.

To go back, see [Update](#update).

## The runner

**Start.** A service on the server reads `ward_checks_waiting` from `/metrics` every 5 seconds. When it is above 0 and the VM is stopped, it calls `instances.start`. When the number is missing, it does nothing and writes a log line: missing does not mean 0. While the VM still stops, it waits until it is stopped. When a start fails, for example because the zone has no capacity or the quota is used up, it writes the reason and tries again after 30 seconds, then 1, 2, 4 and 8 minutes, and then every 10 minutes.

**Upgrade.** Update the setup scripts and the runner in one step. The runner must support `WARD_RUNNER_IDLE_DIR`. With an older runner the idle script cannot switch off the VM.

**Stop.** The runner is busy when its work directory has an entry or a check container runs. `ward runner` makes the entry before it fetches the tree, so a long fetch counts as work. After 10 minutes without either, the idle script blocks new polls and waits for all polls and checks to end. It permits polls and starts the count again if a lease ended during the count or if it finds work again. Otherwise it keeps polls blocked until the next boot and switches off the VM. What a lost VM left in the directory is deleted before the runner service starts, so it does not count.

A check can arrive in the moment of the shutdown. The runner then loses its lease, and nothing is lost for good: after 60 seconds ward counts the check as waiting again, the VM starts again, and the check runs from its beginning. The cost is that minute and one more start.

**Hard limit.** Google itself stops the VM after `runner_max_run_seconds`, also when the system hangs. The time begins again at each start. The default of 4 hours holds three checks of the longest time that ward allows (1 hour each), the fetch of each (10 minutes at most) and the start. A long backlog can reach the limit: the check that runs then starts again from its beginning, after the service has started the VM again.

**Isolation.** Each check runs in gVisor and without a network, except a [named check](#checks-with-egress). A rule of nftables drops every packet that a container sends to the metadata server. It is loaded before the runner service starts, and when it does not load the runner does not start. The VM has no account either, so its metadata holds no credential.

**Network.** A check has no network, and without `runner_cache_from_image` its module cache starts empty. Without the inputs of [Checks with egress](#checks-with-egress), ward refuses each land onto a ref whose check file has a check with `"egress": true`: the land ends with `land_invalid` and the message `check "NAME" needs egress, which the runner entry of the repository does not allow`.

**Disk.** Each check starts with an empty cache, or with `runner_cache_from_image = true` with a copy of `/cache` in the check image, and its checkout and its cache go away when it ends. Each start of the VM deletes what a lost VM left of them before it writes anything, so what checks left on the disk does not stop the setup. A check that uses more than `runner_check_disk_gb` is stopped and fails. A release without this input had no limit, so a check that needs more than 20 GiB needs a larger value. To make checks faster, set that input and put the modules and a build cache into the check image, as [Cache](../../docs/standalone-runner.md#cache) shows.

**A setup that fails**, for example because a registry does not answer, stops the VM after 10 minutes, and the server starts it again while a check waits. The alert "a check waits" tells you.

## Update

- **ward**: set `ward_image` and apply. The old VM stops before the new one starts, so there is always one writer of the state. ward is away for some minutes. Callers try again, and lands go on afterwards. The runner takes the new program at its next start.
- **System of the server**: change `rollout` each month and for each serious vulnerability. Each new VM starts from the newest image of the family.
- **System of the runner**: change `runner_rollout`. The next start updates the packages and deletes the old images, and it keeps the disk.
- **A new VM of the runner**: do this from time to time, for example each month, so that the runner starts from a new image and an empty disk. Set `runner_generation`, for example to the month, and apply when no check runs. The new VM makes a new key. Read it as in step 10 of the [first apply](#before-the-first-apply), set `runner_public_key` and apply again, which replaces the server VM too. Until then ward refuses the new runner, and the checks wait. This is no answer to a break-in: a false pass stays, so follow [the steps for it](#the-key-of-ward-at-motte).
- **A new value of a secret**: add a version, then change `rollout`.
- **Check image**: set `check_image`. Its text is part of each result, so each check runs again. This replaces the server VM too.

An apply that changes the metadata of the runner does not restart it. A change of its machine type stops it, and a check that runs then starts again.

**Go back.** ward refuses a state file that a newer release migrated. So [restore](#backup-and-restore) a backup from before the update, and set the old `ward_image` in the same apply as `restore_backup`. Everything that ward wrote since then is lost, also each land and each check result. To have a fresh backup before an update, change `rollout`, apply, and wait for the backup that runs 15 minutes after the start.

**Go back to a module whose mirrors had a hook secret.** The old `ward_image` alone does not start: it needs `WARD_PUBLIC_URL` and `WARD_HOOK_SECRET_FILE`, which only the old module sets. The module has no switch for it. These things go back together, in this order:

1. Give the key of ward at motte the scope `operator` again.
2. Make sure that `ward-hook-secret` has a value. When you removed it, add `hook-secret` to `secret_names`, apply, and add a version of 16 to 256 random bytes. With a new value, also delete the subscription of ward at motte when it is still there, because motte signs with the old value.
3. Do steps 1 to 3 of [Restore](#restore), with the STAMP of a backup from before the update. This closes the edge.
4. In one change, set the old `ref` of the module, the old `ward_image` and `restore_backup = "STAMP"`, and remove `hook-secret` from `secret_names`: the old module makes the secret itself and refuses the name. The plan must not destroy `google_secret_manager_secret.server["hook-secret"]`. Apply.
5. Go on with step 5 of Restore. With limited `allowed_source_ranges`, add the addresses of motte when you open the edge, because motte calls `/v1/hooks/motte` again.

## The bucket in the project

Without `backup`, the module makes the private bucket `PROJECT_ID-ward-backup` in the region of the server, and the copies go there under `ward/` each day at 03:47 UTC. rclone uses the account of the server, so there is no key. That account can make and read a copy, and can neither replace nor delete one. Google deletes a copy after `backup_retention_days`. For 7 more days an Owner can bring it back with `gcloud storage restore`.

**Nothing outside Google has a copy then.** So the module does not help against these:

- the loss of the project, of the Google account, of the organization or of the billing account;
- a person or a program with the role Owner or Editor on the project who deletes the state and the copies, by mistake or not;
- the loss of the region: the disk, its snapshots and the bucket are all in it;
- a mistake that somebody finds after `backup_retention_days`, because no copy from before it is left.

The code is not in the state: motte has it. What is lost is in ward only: the tokens, the registered keys, the lands, the results of the checks and the audit trail.

Google deletes old copies also when no new ones come, for example while `server_running` is `false`. Before a long stop, set `backup_retention_days` higher, and do it more than a day before the first copy that you need reaches its last day, because Google can follow the old rule for 24 hours after a change. Or hold a copy as step 1 of [Restore](#restore) shows, or download it.

A thief on the server VM can add a copy with a mark that fits and any STAMP. After a break-in, take only a copy whose two objects have a creation time from before it. Google sets that time, and `gcloud storage ls -l` shows it.

### Turn the outside backup on

1. Make [the outside bucket](#the-outside-bucket), its lock and its key.
2. Take the bucket in the project out of the state. The bucket and its copies stay, and Google still deletes each copy after its days. **Without this step the apply fails in the middle**, because the bucket is protected, and ward can stay away until you repeat it.

   ```bash
   tofu state rm 'module.ward.google_storage_bucket.backup[0]'
   ```
3. Set `backup` and apply. The plan must not destroy the bucket. This replaces the server VM, and takes its rights on the bucket in the project away.
4. Fill the secret `ward-backup-key` within 15 minutes, before the first backup. When you were later, change `rollout` and apply.
5. Wait for the first backup and restore it once as a test. `restore_backup` reads only the bucket that is set, so an older copy needs step 2 of the other direction first. Delete the old bucket by hand when you no longer need its copies.

### Turn the outside backup off

1. Read above what you lose.
2. When the bucket `PROJECT_ID-ward-backup` is still there from an earlier time, take it back into the state: remove `backup` from the root module, then run

   ```bash
   tofu import 'module.ward.google_storage_bucket.backup[0]' PROJECT_ID/PROJECT_ID-ward-backup
   ```
3. Remove `backup` and apply. This makes the bucket, replaces the server VM, and deletes the secret `ward-backup-key` with its versions. The first copy comes 15 minutes later.
4. Revoke the key at the other provider. The copies there stay until you or the lifecycle rule of that bucket delete them.

## The outside bucket

With `backup`, the copies go to an S3-compatible bucket at another provider, and the module makes no bucket in the project. This example uses Cloudflare R2:

```bash
npx wrangler r2 bucket create example-ward-backup
npx wrangler r2 bucket lock add example-ward-backup ward ward/ --retention-days 90
```

R2 has no token that can write but not delete. The narrowest one is "Object Read & Write" for the one bucket. The bucket lock is what protects the backup: it refuses each overwrite and each delete, also from this token. **The lock does not stop new objects.** Who has the key can write a new backup with a mark that fits. The thief also chooses its STAMP, which can name a day before the theft. So after a theft of the key, do not choose a backup by its STAMP. Use one of these:

- a backup whose digest you wrote down at another place before the theft. The digest is the text of `PREFIX/complete/STAMP`;
- a backup whose two objects, `PREFIX/state/STAMP.db.gz` and `PREFIX/complete/STAMP`, have a time from before the theft in the list of the provider. The provider sets that time when it stores an object, and a client cannot choose it. Read it as `LastModified` of the S3 API or in the console. `rclone lsl` shows another time, which the client sent.

The lock of an object ends after its days. Then the key can replace or delete the object, and a replaced one has a new time.

Do not give the server a token that can change the bucket settings. Add a lifecycle rule that deletes objects after more than 90 days when you want no older ones.

The secret `ward-backup-key` is an AWS credentials file:

```ini
[default]
aws_access_key_id = ACCESS_KEY_ID
aws_secret_access_key = SECRET_ACCESS_KEY
```

A copy holds the hashes of tokens, the public keys and the audit trail, and no private key. Treat it as private.

## Backup and restore

Each day, and 15 minutes after each start of the server VM, a service copies the state file while ward runs. It uses the backup function of SQLite, so the copy is one consistent state. It tests the copy with `integrity_check`, uploads it to the bucket as `PREFIX/state/STAMP.db.gz`, reads it back, compares it, and only then writes `PREFIX/complete/STAMP`. **Only a copy with this mark is a backup.** The mark proves that the copy is complete, not who made it. The clones are not in it, because ward makes them again from motte. All of this is the same for both buckets. In the bucket in the project, PREFIX is `ward`.

Google also keeps a snapshot of the disk for each of the last 14 days. They help against a mistake, and not against the loss of the project or of the region.

### Restore

**A backup brings back rights that somebody revoked after it.** So nobody but you may reach ward until you revoked them again (`docs/architecture.md`, section State store). The plan refuses `restore_backup` until an earlier apply has closed the edge.

1. Choose a STAMP of `PREFIX/complete/`, for example `20260102T034700Z`. In the bucket in the project, this lists them with their creation times:

   ```bash
   gcloud storage ls -l gs://PROJECT_ID-ward-backup/ward/complete/
   ```

   There, hold both objects of the STAMP before any apply, so that Google does not delete them in the recovery. A higher `backup_retention_days` is not enough, because Google can follow the old rule for 24 hours after a change. Go on only when the second command prints `True` for both:

   ```bash
   for object in state/STAMP.db.gz complete/STAMP; do
     gcloud storage objects update gs://PROJECT_ID-ward-backup/ward/$object --temporary-hold
     gcloud storage objects describe gs://PROJECT_ID-ward-backup/ward/$object --format 'value(name, temporary_hold)'
   done
   ```

   When the rule already deleted one of them, an administrator can bring it back with `gcloud storage restore` for 7 days; hold it then, and only after that go on.

   After a theft of the backup key or a break-in on the server VM, read first the section of your bucket, [in the project](#the-bucket-in-the-project) or [outside](#the-outside-bucket). Write down what you know of the time after it: revoked tokens and keys, and lands.
2. Set `recovery_source_ranges` to your own addresses, and apply. This closes the edge, and replaces the server VM so that it starts no runner. Google needs some time to apply the rules everywhere. Go on only when this prints 404 at another address, better at some of them, and something else at yours: 401, or 502 or 503 while ward does not run.

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' 'https://ward.example.com/v1/lands?repo=native:REPOSITORY'
   ```

   An open edge gives 401 at every address.
3. When somebody lost a right since the backup, take the scope `merge` away from the key of ward at motte. See the table below.
4. Set `restore_backup = "STAMP"` and apply. The plan compares every rule that works now with the closed edge, and refuses when one differs. The new server VM fetches the copy, compares it with its mark, puts it in the place of the state, and starts ward. It does this once for a stamp. The old state stays on the disk as `before-STAMP-...`.
5. Check that `/ready` answers 200. **Revoke again** each token and each key that somebody revoked since the backup. Look at the open lands: for every repository, ask `GET /v1/lands?repo=REPO&state=STATE` with each of the states `queued`, `checking` and `landing`.
6. Remove `restore_backup` and `recovery_source_ranges`, and apply. This replaces the server VM once more, opens the edge and lets the runner start.
7. When each land that must not run has ended, give `merge` back. Until then every land fails.
8. In the bucket in the project, take the hold away: run `gcloud storage objects update` with `--no-temporary-hold` for the same two objects. With the hold, they stay for good.

A restore that loses its power goes on at the next start, also when you removed `restore_backup` in the meantime. So open the edge only after step 5.

This runs without a caller as soon as ward starts in step 4:

| What | In the recovery | Can it act for somebody whose right was revoked? |
|---|---|---|
| A land that was open in the backup and waits for no check | goes on at once, with the branch as it is in motte now | **Yes.** ward checks the right when it accepts a land, not later. Without the scope `merge`, motte refuses it, and the land ends with an error |
| A land that waits for a check | waits, because no runner works; goes on after step 6 | **Yes**, after step 6. It has no cancel, so let it end before you give `merge` back |
| A land that landed after the backup | goes on like the ones above; motte answers a repeat of the same try with its first result | the same |
| The runner | the server does not start it, and the edge refuses it. One that still runs stops when it is idle | no |
| The check requests | ward replaces a request that waited too long with a new one | no: no runner takes it before step 6 |
| The prune | deletes at the start, and then each hour, the lands that ended and the requests that closed more than 30 days ago. When you need them, read them in the backup itself: it is a SQLite file, packed with gzip | no |
| A land that ward passed on to another ward | goes on there, and needs nothing of this ward | **Yes.** Taking `merge` away here does not stop it; ask the operator of the other ward |
| Mirrors | copy the refs that motte has now to the remote, with their own credentials, which the missing `merge` does not stop. A seed that was in progress goes on; it writes to motte and needs `merge`. The reads of motte go on, from new cursors when motte no longer has the events since the backup | no: they follow motte and no caller |

After it, make the user tokens again that are newer than the backup, and send each land again that is newer and not on its ref. ward does not know them.

**After the loss of the state disk**, step 2 makes a new disk. ward starts with an empty state behind the closed edge, and writes backups of it, so keep the STAMP that you chose.

**After the loss of the project**, only an outside bucket has a copy. The steps are the same in a new project, with these differences:

- Before step 2, do the steps of [Before the first apply](#before-the-first-apply) again: a new project, a new bucket for the state of OpenTofu or Terraform, and a new key of ward at motte, without `merge` when step 3 needs that. Remove the old key there. The outside bucket stays; make a new key for it.
- In step 2, set `runner_public_key = null`, because the key of the old runner is gone. This apply makes the edge, closed from its first rule. Then set the DNS records and wait for the certificate, fill `ward-backup-key` and the secrets of the mirrors, and leave `ward-motte-key` empty. ward does not start without it, so there is no empty state, and the `curl` at your address prints 502 or 503.
- After step 4, the log of the server says that the backup is restored. Fill `ward-motte-key` then; ward starts within seconds.
- Add the new `nat_address` at motte when it limits its callers, and read the public key of the runner as in the first setup. Set `runner_public_key` in step 6.

**The first start with a new disk** reads the whole disk before it formats it, because only a disk that is zero to its last byte is new. For 20 GiB this takes about 2.5 minutes, an estimate from the 146 MiB/s that Google gives for this disk. The unit has no start timeout that could cut it off.

**When the server does not format or mount the disk**, its log says why. A disk with a damaged file system is not empty, and a disk with a read error is not formatted either. Take a snapshot, and repair it on another VM with `e2fsck -b 32768`. Or restore a backup on a new disk: set `deletion_protection = false` and apply, and in step 2 add `-replace=module.ward.google_compute_disk.state -replace=module.ward.google_compute_instance.server` to the apply. This also takes the protection of the bucket in the project away, so look that the plan does not destroy `google_storage_bucket.backup`. Set `deletion_protection` back in step 6.

As a test, call the module with another `name`, another `hostname`, `server_running = true`, `runner_public_key = null`, no `mirrors`, the same `backup`, `recovery_source_ranges` and then `restore_backup`. **Use a key at motte that has only the scope `read`**, or the test server works on the real lands. With an outside bucket, it also writes its own backups there, so give it a key of the bucket that can only read: its restore works, and its own backup then fails. Without one, the test has its own empty bucket. After the apply with `recovery_source_ranges`, copy the backup to it, here for the `name` `ward-test`:

```bash
for object in state/STAMP.db.gz complete/STAMP; do
  gcloud storage cp gs://PROJECT_ID-ward-backup/ward/$object gs://PROJECT_ID-ward-test-backup/ward/$object
done
```

## Alerts

| Alert | Meaning |
|---|---|
| server not ready | `https://hostname/ready` fails from more than one place for 5 minutes; also on while `server_running` is `false`, and in a recovery while the server VM is replaced |
| a check waits | the count was above 0 for 10 minutes without a break; the runner does not start, or it has too much work. A steady flow of new checks can cause it too, although each one waits for a short time only |
| waiting checks unknown | the server did not read `ward_checks_waiting` for 10 minutes, so nothing starts the runner |
| events of motte not read | only with a mirror: ward did not read each mirrored repository to its newest event for 5 minutes, or its age is unknown, for example because ward does not run |
| mirror behind | only with a mirror: a change waits for its mirror for 30 minutes, or its age is unknown. See [Mirrors](#mirrors) |
| runner does not stop | the runner has run for more than 6 hours, although Google should stop it before that |
| no backup | no complete backup is known that is younger than 26 hours. The server says each minute that its last one is fresh, and the alert comes 10 minutes after the last of these, so it is also on when that service is dead, and on a new disk or after a restore until the first backup |

Look at the lines of the server with:

```bash
gcloud logging read 'jsonPayload.event!="" AND logName="projects/PROJECT_ID/logs/ward"' --project PROJECT_ID --limit 20
```

The module sends to `notification_channels` and has no paging service.

### Checks with egress

A check that downloads Go modules needs a way to the module proxy. Name the check and the hosts:

```hcl
egress_checks = { "native:REPOSITORY" = ["test"] }
egress_hosts  = ["proxy.golang.org", "sum.golang.org"]
```

Both are empty by default. The check also needs `"egress": true` in the check file of the repository. A check that is not named has no network, also when it runs on the same VM. The hosts are one list for the whole module: each named check of each repository reaches all of them.

Set these variables in the command of the check, so that Go never clones from another host and never writes `go.mod`:

```json
{"name": "test", "egress": true, "run": ["env", "GOPROXY=https://proxy.golang.org", "GOSUMDB=sum.golang.org", "GOFLAGS=-mod=readonly", "go", "test", "./..."]}
```

A named check is on a container network of its own without a way out. A rule of nftables lets it reach one port of the VM and drops the rest: the metadata server, the other ports of the VM, the network of the VPC, name servers and the internet. Another container on that network is out of reach too. On that port, a small proxy (`egress.py`) passes a connection only when all of this holds:

- The request is `CONNECT` with the exact name of a listed host and port 443.
- The name has public addresses only.
- TLS begins, the name inside it (SNI) is the same, and the client does not hide another name (Encrypted Client Hello).

The proxy runs as a user of its own, cannot read the directory of the runner, and gets no key. The rules also keep that user away from the metadata server and from private addresses, except for questions to a name server. All named checks share the proxy, so one of them can use it up and slow the others down. Its log has a line for each connection, with the number of bytes that the check sent: `journalctl -u ward-egress`.

**What a check can send out.** The proxy does not open TLS, so it does not see what passes. **With a module proxy in the list, a check can send data to anyone:** the public module proxy asks the server of each module path that it gets, so a path below a domain of the attacker, with the data in it, reaches the attacker. It also keeps public lists of the paths that it saw. The checksum server gets module paths too. Behind the addresses of a large provider there can also be other services, which a client can ask for inside TLS in spite of the name outside. So name only checks of code that you would publish, or whose authors and dependencies you trust with it. For private code, name no check: put its modules in the check image or in the repository.

The check itself holds no key. Data that it can read are the files of its tree, its diff, its cache and its image. Each check has a cache of its own, so it reads nothing that another check left.

A change of `egress_checks` counts for each check that starts after the server has restarted, and a change of `egress_hosts` from the next start of the runner VM. **A check that runs already keeps its hosts until it ends.** To cut it off at once, stop the runner VM: `gcloud compute instances stop ward-runner --zone us-east1-b --project PROJECT_ID`.

## Price

List prices in us-east1 in December 2026, for a month of 730 hours, with the runner on for 60 hours ([Compute Engine](https://cloud.google.com/compute/vm-instance-pricing), [disks](https://cloud.google.com/compute/disks-image-pricing), [network](https://cloud.google.com/vpc/network-pricing), [NAT](https://cloud.google.com/nat/pricing), [Cloud Armor](https://cloud.google.com/armor/pricing)):

| Part | USD per month |
|---|---|
| Server `e2-small` | 12.23 |
| Its disks: 10 GiB for the system, 20 GiB for the state | 2.40 |
| Cloud Armor: the policy and 2 rules | 7.00 |
| Cloud NAT with its address | 5.00 |
| Snapshots, secrets, logs and traffic (estimate) | 0.80 |
| **Server part** | **about 27** |
| Runner `n2-standard-4`, 60 hours | 11.65 |
| Its disk, 70 GiB | 7.00 |
| **Runner part** | **about 19** |
| **ward alone** | **about 46** |

- Each 10 more hours of the runner cost 1.94. Always on, it costs about 142 in place of 11.65.
- **The load balancer is not in the sum.** Google takes one price for up to 5 forwarding rules of a project, and the motte module in the same project already pays it. Without motte in the project, add about 18.
- Each 10 GiB more of the runner disk cost 1.00, also while the VM is stopped.
- Each mirrored repository without changes makes about 263,000 requests a month, 1.5 GB with their answers. Cloud NAT takes about 0.07 for it. Traffic to another region or provider costs more.
- Alerts cost nothing now. Google plans to charge not before September 2027: 0.35 for each metric in an alert. The two alerts of a mirror then add about 0.75, with the points that they read.
- Limited `allowed_source_ranges` add one rule of Cloud Armor for `/ready`, 1.00, and one more for each group of 4 ranges after the first. The runner is one of them.

The bucket in the project costs about 0.02 for each GiB, in the estimate above. Google also counts a deleted copy for its 7 days. An outside bucket is extra.

## What is proven

Without a real project, these parts ran:

- The tests of the module, and a full plan with fake values, each with OpenTofu and with Terraform 1.15.5, and with and without `backup`.
- The scripts of the server against a fake Google API and a fake `/metrics`: count above 0, 0, missing, an API error, a VM that stops, and a refused start.
- A backup and a restore with a real ward under constant writes, and rclone to a local S3 server. A land that waited for its check in the backup went on after the restore.
- The same backup and restore for the bucket in the project, also on an empty disk: with the settings that the module makes, a real ward under constant writes, and rclone, first to a local directory, then with its Cloud Storage backend to a small stand-in for the API. The stand-in allows only to make, read and list objects. The backup needed nothing more, and an overwrite and a delete were refused.
- A restore that is killed before each of its changes of the disk, and then a start with the same stamp, without one, and with another one. The disk was a directory, so this does not prove the order in which a real disk keeps the writes.
- The test for an empty disk, with the real programs: a file system with a damaged first block, and data in the last byte only.
- The check of the closed edge, with the real provider of OpenTofu against a local copy of the API.
- A lease that a killed runner lost: ward counted the check again, the service asked for the start, and the land finished.
- The proxy for checks with egress, with a test for each refusal. The Go checks of two public repositories ran through it from an empty module cache.
- In CI, the same Debian 13: a container of gVisor on the network of these checks reaches a listed host and builds and tests both repositories. It reaches no other host, no metadata server, no name server, no address of the internet, no other port of the VM and no other check. Each of these has a control that passes on another network or without the rule.
- In CI (`.github/workflows/gcp.yml`), Debian 13 with the real start script: the setup, the key, a second start, the shutdown, and that a container can neither read nor write the metadata server with the rule, and can do both without it.

Only a real apply can prove these: the rights of the accounts, the certificate and the edge, Container-Optimized OS with these units, gVisor with the KVM of a nested machine, the guest attributes, `max_run_duration`, the alerts, the lock of the outside bucket, that rclone gets the account of the VM and that the roles on the bucket in the project are enough, that Google deletes its old copies, that the edge is closed everywhere, that a new `runner_generation` replaces the VM, and the time from a waiting check to its start.
