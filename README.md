# ward

ward is the forge layer on top of [motte](https://github.com/majorcontext/motte): change requests, review, the merge queue, CI orchestration and mirroring to external git hosts. motte holds the mechanism (objects, refs, ref events, git smart HTTP, land). ward holds the policy and the workflow.

Status: early. The repository holds the specification, the mirror (including a GitHub App credential), the always-green land of a branch through motte (checks that a runner proves, a queue for each ref), and the image and Helm chart. Everything else in `docs/architecture.md` that is marked Planned is intent only.

Read `docs/architecture.md` for the design. Read `AGENTS.md` before you change the repository.

License: MIT.

## Running checks

A check can name the files that it reads with `inputs`, a list of paths. ward then runs it on a tree that holds only those files, and reuses its pass while they are unchanged, so several projects can share one repository and a land runs only the checks that it can affect (see `docs/architecture.md`, Checks, Inputs). When a check has `inputs`, each top-level directory except `.ward` must be an input of a check or a name in the list `unchecked`, or the land fails. It needs the scope `import` on the motte key of ward. Go modules that share a repository need a `go.work` for each project and a guard (see `docs/architecture.md`, Go projects in one repository).

ward never runs a check. A runner does, and ward needs one runner entry for each repository that has a `.ward/checks.json`. Runners pull: a runner dials out to ward, long-polls for a lease on a request, renews the lease while it runs, and posts the result with its own check token. A runner needs no inbound network, so it can sit behind a firewall or a tunnel. Each runner has its own key (`kid`), listed in the `kids` of each repository that it may serve. A runner must run its checks under gVisor unless the entry of the repository says `"min_isolation":"container"`. The wire is the Go package `runnerproto` (JSON schema: `runnerproto/runner.schema.json`).

| | External runner | `ward runner` |
|---|---|---|
| What it is | A service that you already have, or write: it leases a check request and posts a result. | A process of this repository. It fetches the exact tree from motte and runs each check in a sandbox. |
| Setup | An entry in `WARD_RUNNERS` (`repo`, `kids`, optional `min_isolation`, `env`). | The same entry, plus the environment of `ward runner`, or `ward runner install`. |
| Sandbox | Its own. | A container through any OCI engine (Docker, Podman), under gVisor (`runsc`) by default; the runner fails at start without `runsc`, and only an explicit `container` setting runs without it. |
| Needs | Whatever the service needs. | A container engine and a check key that ward trusts. ward gives it a one-minute read grant of motte for each lease. |

A runner can live on any bare-metal Linux host of any provider, or on your own hardware. ward holds no provider code. The host needs a container engine, `runsc` with `/dev/kvm`, a cache directory on local disk and outbound HTTPS. `ward runner install` checks the host, writes the systemd unit and the environment file, and prints what is missing.

No specific vendor is required for either. See `docs/standalone-runner.md` to run `ward runner` on Kubernetes (the chart value `runner.enabled`) or on a Linux machine. The wire and the variables are in `docs/architecture.md`, Runner protocol and Standalone runner. `deploy/gcp` is an OpenTofu and Terraform module that runs the server and a runner on Google Cloud. See `docs/home-on-another-server.md` for a repository that motte keeps on another server.

## Developing ward

ward lands its own changes through ward. The file `.ward/checks.json` lists the required checks: `static` (build, vet, lint and gofmt) and `test`. The GitHub jobs `chart` and `leak` stay outside it: `chart` needs `helm`, which a check environment does not guarantee, and `leak` needs the secret `LEAK_DENYLIST`, which a check must never receive.

The local loop:

1. Clone the repository and create a branch.
2. Run `ward check` at the root. It runs every check of `.ward/checks.json` in the working tree and prints a pass or fail summary with the time of each check. `ward check --only NAME` runs one. A check with `inputs` runs in a directory that holds only those files. The run is local. It never contacts a ward server and posts no result, so a pass here does not count for a land.
3. Push the branch.
4. Run `ward land REPO BRANCH` (see `docs/architecture.md`, Land). An operator cancels a land that has not begun its final call with `ward land --cancel ID`. The runner of the repository proves each check on the exact tree, and the land moves `main` only when every check passed.

A person needs no identity provider, no tunnel and no box. `WARD_URL` and `MOTTE_URL` are the addresses of the deployments, and `REPO` is the repository path. An operator who holds an operator token (`WARD_TOKEN`, or `WARD_KEY_FILE` and `WARD_KID` of a trusted key) issues a token for you:

```
WARD_URL=$WARD_URL ward token create --principal you@example.test --repo native:REPO
```

The command prints the token once. The token lives at most 24 hours (`--ttl`). `ward land` sends it as a bearer token. Git talks to motte, which holds its own per-user tokens: the same operator issues one with `motte token create` (see motte), and Git sends it as the password.

```
git clone https://you:MOTTE_TOKEN@MOTTE_HOST/git/REPO.git && cd REPO && git switch -c my-change
ward check
git push origin my-change
WARD_URL=$WARD_URL WARD_TOKEN=WARD_TOKEN ward land REPO my-change
```

`ward token list` shows the tokens and `ward token revoke ID` revokes one. `ward key add`, `list`, `repos` and `revoke` manage the registry of device keys and of the keys of other servers, which sign a token for each request instead (see `docs/architecture.md`, Human identity). `ward audit` prints who landed and who changed a key.

With a registered key, `ward land` needs no token and no browser. It signs a token of 60 seconds for each request:

```
WARD_URL=$WARD_URL WARD_SIGNER=motte-key ward land REPO my-change
WARD_URL=$WARD_URL WARD_AGENT_KEY_FILE=agent.key WARD_DELEGATION_FILE=agent.delegation ward land REPO my-change
```

The first line signs with a device key that an external signer holds, such as `motte-key` of motte, which is the default on macOS. The second line signs as an agent, with a delegation of the scope `land` that a device key signed. A delegation lives at most 12 hours. `WARD_HEADERS_FILE` names a file of `Name: value` lines that `ward land`, `ward token`, `ward key` and `ward audit` add to every request, for a proxy at the edge that wants a header of its own. Keep the file at mode 0600: ward does not check its mode. `docs/architecture.md`, Client credentials, gives the order of the credentials.

To test a credential and land nothing, name a branch that does not exist, from a directory outside a git working tree. ward answers `land_invalid` when it accepts the credential and `unauthorized` when it does not. The failed land stays in the list of lands.

`git push` writes a branch and never a protected `main`: only `ward land` lands a branch.

A deployment that trusts an OIDC issuer (`WARD_OIDC_*`) lets you sign in without a token: `WARD_OIDC_ISSUER=ISSUER WARD_OIDC_CLIENT_ID=ID ward login` runs the OAuth device flow and saves the token with mode 0600, and `ward land` uses it. An identity-aware proxy that signs a JWT in its own header, such as Cloudflare Access, is one configuration of the same verifier (see `docs/architecture.md`, Human identity). Behind such a proxy, `ward land` and the operator commands send `WARD_ACCESS_TOKEN` in the header `WARD_ACCESS_HEADER` (default `cf-access-token`), and `ward land` needs no other credential. ward serves TLS itself when `WARD_TLS_CERT` and `WARD_TLS_KEY` are set.

A box that runs the same commands is an optional place to work. The local loop needs no box.
