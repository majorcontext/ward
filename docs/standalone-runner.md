# Running `ward runner`

`ward runner` receives check requests from ward, fetches the exact tree from motte, runs each check in a sandbox and posts the result. The contract is in `docs/architecture.md`, Standalone runner.

## How a runner gets work

The runner polls ward (`POST /v1/runner/leases`), so ward never connects to it. It needs outbound HTTPS to ward and to motte, and nothing inbound. The lease ends when the runner stops renewing it, and ward then leases the same request again. Behind a tunnel, expose `POST /v1/runner/leases`, `POST /v1/runner/leases/{lease_id}/renew`, `POST /v1/runner/leases/{lease_id}/grant` and `POST /v1/results`. A poll lasts up to 20 seconds.

A `WARD_RUNNERS` entry: `{"repo":"native:widgets","kids":["metal-1","metal-2"],"env":"IMAGE-DIGEST"}`. The default `min_isolation` is `gvisor`.

## Identity and isolation

Each pull runner has its own key, an ML-DSA-65 key that `ward runner install` makes. Put the public key in `WARD_TRUSTED_KEYS` with the scopes `runner` and `check`, and the `kid` in the `kids` of each repository that the runner may serve. A runner gets only requests of those repositories. ward rejects a result from a runner that is not in `kids` of the repository, or that did not lease the request. To revoke one runner, remove its `kid`, or remove its key from `WARD_TRUSTED_KEYS` and from `WARD_TRUSTED_KEYS_WD1`: no other runner changes.

The runner reports its sandbox in each poll. ward refuses a runner whose sandbox is weaker than `min_isolation` of every repository that it serves. A repository allows `container` only when its entry says `"min_isolation":"container"`. There is no global switch that lowers it.

## What you need

- ward, and a `WARD_RUNNERS` entry for each repository, as above. Use the digest of the check image as `env`, so a new image proves each check again.
- A key pair for check tokens. Put the public key in `WARD_TRUSTED_KEYS` of ward with a `kid` and the scopes `check` and `runner`. Give the private key (an ML-DSA-65 PKCS#8 PEM file, made with `ward keygen`) to the runner with `WARD_RUNNER_KID` and `WARD_RUNNER_KEY_FILE`.
- No motte grant. For each lease the runner asks ward for a motte `read` grant of the repository of the lease, which lives one minute, and asks again 15 seconds before it expires. It holds no grant after the lease ends. The key of `WARD_MOTTE_KEY_FILE` of ward signs it, so that key needs the motte scope `read`. A runner that has `WARD_RUNNER_MOTTE_GRANT_FILE` set refuses to start: remove the variable and the file.
- A container engine (`docker` or `podman`), and an OCI image in which the checks run. The image holds the tools that the checks call. The default network is `none`, so the image must hold what a check needs, or you set `WARD_RUNNER_NETWORK`.
- For a check with `"egress":true` in the check file, an engine network of its own and a proxy on it, set with `WARD_RUNNER_EGRESS_NETWORK` and `WARD_RUNNER_EGRESS_PROXY`, and optionally `WARD_RUNNER_EGRESS_CA_FILE` for a proxy that ends TLS. The check gets the proxy in `HTTPS_PROXY` and `HTTP_PROXY`; every other check gets them empty. The runner entry of the repository must list the check in `egress_checks`. With the chart, set them in `runner.extraEnv`, and mount the bundle with `runner.extraVolumes`.
- For gVisor, `runsc` installed and registered as a runtime of the engine. `WARD_RUNNER_SANDBOX=auto` (the default) means `gvisor`, and the runner fails at start without `runsc`. It never drops to a container. Set `container` to run without `runsc`, for repositories whose entry allows it.

## The host contract

A runner lives on any Linux host that provides these. Provisioning stays outside ward: use any provider, a module of your own, cloud-init, or a machine that you built by hand.

- A container engine (`docker` or `podman`). With rootless `podman` the runner passes `--userns keep-id`, so the check runs as the uid of the runner and can write its work and cache directories.
- `runsc` registered as a runtime of the engine, and `/dev/kvm` usable by the service user.
- A cache directory and a work directory on local disk. Not a network file system, not `tmpfs`.
- Outbound HTTPS to ward and to motte.
- A service user and the `ward` binary.

## Install on a Linux machine

```
ward runner install --ward-url https://ward.example.org --kid metal-1 \
  --motte-url https://motte.example.org \
  --image registry.example.org/check-env@sha256:...
```

The command checks the host, writes `/etc/systemd/system/ward-runner.service` and `/etc/ward-runner/runner.env`, creates the check key, the cache directory and the work directory when they are absent, and prints the `WARD_TRUSTED_KEYS` entry. It prints each missing prerequisite that it checks (the engine and `runsc` executables, and KVM) and exits 1. It does not check that the engine registered `runsc`. Fix those, add the key and the `kid` to ward, and run `systemctl daemon-reload && systemctl enable --now ward-runner`.

## Cache

With `WARD_RUNNER_CACHE_DIR` each check gets a cache of its own on local disk. It is empty when the check starts, or a copy of the one in the image (see below), and the runner removes it when the check ends. The check sees it at `/cache`, read-write, and `GOCACHE`, `GOMODCACHE` and `XDG_CACHE_HOME` point into it. No check reads what another check wrote. A runner that is killed cannot remove the directories of its checks: while it is stopped, delete `check-*` in the cache directory and in the work directory, and the containers `ward-check-*` of the engine. A runner of an earlier release kept other directories in the cache directory. They have no use now, so delete them too.

One check may use at most 20 GiB for its checkout and its cache, and `WARD_RUNNER_CHECK_DISK_GB` sets another limit (see [Disk](architecture.md#standalone-runner)). Give the disk room for the images, for this limit times `WARD_RUNNER_CONCURRENCY`, and 1 GiB more: below 1 GiB of free space or 50000 free inodes the runner takes no new check and stops the one that holds the most. An earlier release had no limit, so a check that used more than 20 GiB passed there and fails now: set a larger limit before the update.

To make checks faster, put a warm cache into the image of the checks, in `/cache`, and set `WARD_RUNNER_CACHE_FROM_IMAGE=true`. Each check then starts with a copy of it, which it may change. Only the build of the image writes the original: a check cannot change the image, and the operator chooses it. For Go, run the slow parts of the checks once when you make the image. Do it in `/work`, the directory of a check, because Go keys its build cache by directory:

```dockerfile
FROM registry.example.org/check-tools@sha256:... AS warm
ENV GOCACHE=/cache/go-build GOMODCACHE=/cache/go-mod
COPY . /work
RUN cd /work && go vet ./... && go test -race -run '^$' ./...

FROM registry.example.org/check-tools@sha256:...
COPY --from=warm /cache /cache
```

Build the image from a commit that has landed, never from a branch: what a build writes to `/cache`, each check reads. One image serves one level of trust. Every check of the runner can read its `/cache`, so put only public modules there, and build output of code that the authors of every repository of the runner may read. Give a repository that others may not read a runner and an image of its own. Go uses only the parts of a cache that fit the tree, so an older image gives a slower check and not another result. Without a network a check has only the modules of the image, so make a new image when a module changes, or let the check [reach a module proxy](architecture.md#standalone-runner). `/cache` holds only files and directories, no links, and at most 8 GiB, and the image does not declare it as a volume. Each check pays for the copy, about 10 seconds for 1 GB of small files, so keep out what the checks do not need.

## A Linux machine by hand

1. Install the engine, and `runsc` if you want gVisor. Install the `ward` binary.
2. Create the user `ward-runner` that may use the engine.
3. Write the check key file with mode 0600, owned by that user.
4. Write `/etc/systemd/system/ward-runner.service`:

```ini
[Unit]
Description=ward check runner
After=network-online.target

[Service]
User=ward-runner
Environment=WARD_RUNNER_WARD_URL=https://ward.example.org
Environment=WARD_RUNNER_KID=runner-1
Environment=WARD_RUNNER_KEY_FILE=/etc/ward-runner/check-key
Environment=WARD_RUNNER_MOTTE_URL=https://motte.example.org
Environment=WARD_RUNNER_SANDBOX=auto
Environment=WARD_RUNNER_ENGINE=podman
Environment=WARD_RUNNER_IMAGE=registry.example.org/check-env@sha256:...
Environment=WARD_RUNNER_CONCURRENCY=2
Environment=WARD_RUNNER_WORK_DIR=/var/lib/ward-runner
StateDirectory=ward-runner
ExecStart=/usr/local/bin/ward runner
Restart=always

[Install]
WantedBy=multi-user.target
```

5. Run `systemctl enable --now ward-runner`.

## Kubernetes

Set `runner.enabled=true` in the chart `charts/ward`, and fill `runner.image`, `runner.checkKey`, `runner.motte.url` and `runner.sandboxImage` (see `charts/ward/ci/runner.yaml`). The chart creates a Deployment `RELEASE-runner` and no Service, because the runner polls ward. Put `runner.checkKey.kid` in the `kids` of an entry of `runners`. Build the runner image from `images/ward-runner/Dockerfile`: it holds `ward` and podman.

A container engine in a pod needs rights. Either set `runner.privileged=true`, or give the pod an engine through `runner.extraVolumes`, `runner.extraVolumeMounts` and `runner.extraEnv`. A node engine socket resolves the tree directory on the node, so a path of the pod must also exist on the node. Isolate the runner pod: it holds a check key that gets motte read grants, and the checks of a repository are code that its authors wrote.

## Writing another runner

Read `runnerproto/runner.schema.json`. A Go runner imports `runnerproto`. A runner in another language polls and renews leases and posts results as the schema says. Its tokens follow the Caller token contract of the architecture: an ML-DSA-65 signature under the context `ward-token-v2`, with the prefix `wd2.` over the base64url payload text without padding.
