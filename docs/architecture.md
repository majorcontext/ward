# Architecture

This document is the contract for ward. A change in behavior updates this document in the same pull request. A section marked Planned is intent only. It is not built and it binds nothing until a change moves it into the contract.

## Goals and non-goals

Goal: ward is the forge layer on top of [motte](https://github.com/majorcontext/motte). motte is mechanism only: objects, refs with generation compare-and-swap, protected refs, ref-change events, git smart HTTP and the batched server-side land. ward holds the policy and the workflow: change requests, review, the merge queue, CI orchestration and mirroring to external git hosts.

Non-goals:

- No storage of git objects or refs. motte stores them. ward keeps a clone of a repository only as a disposable cache.
- No compute. The ward service runs no build, test or CI job itself. `ward runner` is a separate process that runs checks (see Standalone runner). A compute service runs jobs (see CI orchestration).
- No user accounts. A caller authenticates with a signed token, and ward verifies it (see Caller token). ward keeps no user table and no password.
- No change to motte. ward uses the motte interfaces that `docs/architecture.md` of motte lists, and it adds none.
- No multi-region mirror. One ward service serves the motte store that it is configured for.

## Components

| Component | Responsibility | Phase |
|---|---|---|
| `cmd/ward` | Process: `ward` serves, `ward version` prints the version, `ward land` lands a branch (see Land), `ward token` and `ward login` manage the credential of a person (see Human identity), `ward check` runs the checks of a working tree locally (see Local check), `ward runner` runs a check runner (see Standalone runner). It also serves as the `GIT_ASKPASS` helper (see Git access). A help flag (`-h` or `--help`) of the command or of a subcommand prints the usage to standard output and exits 0. A usage error, such as an unknown flag, prints the error and the usage to standard error and exits 2. | W2, W3 |
| `internal/config` | Reads the environment (see Service). | W2 |
| `internal/token` | Caller token verifier (see Caller token). | W2 |
| `internal/identity` | The seam that turns the credential of a request into claims, its suite and its three implementations, and the per-user token store (see Provider seams). | W5 |
| `internal/workflow` | The seam `workflow.Driver` (resumable steps over durable state, one run of a key at a time), its suite and its implementations `local` and `manual` (see Durable work). | W7 |
| `wardapi` | The public wire types: the land request, the land view, the error body and the error codes. `ward land` and the server both use them, so no type is copied. | W3 |
| `internal/server` | HTTP routes, error envelope, token checks, status API, land route. | W2, W3, W4 |
| `internal/land` | The land (see Land): the land queue, the train and the calls to motte. | W3, W5 |
| `internal/check` | Checks (see Checks): the check file, the result store, and the delivery of check requests to the runner. | W5 |
| `runnerproto` | The public wire protocol of a check runner (see Runner protocol): request, lease, result, check token and the JSON schema. | W6 |
| `internal/runner` | `ward runner` (see Standalone runner): the lease poll, the tree fetch from motte and the post of the result. `internal/runner/sandbox` is the sandbox seam with the implementations `container`, `gvisor` and `fake`. | W6 |
| `internal/dispatch/pull` | The lease queue of the runners (see Dispatch). `internal/runner/install` is `ward runner install` (see Runner host). | W6 |
| `internal/gitremote` | The seam `gitremote.Remote` (list the refs of a git remote and push refs to it), with the implementations `gitbin` (the git binary) and `fakeremote` (memory), and its suite `remotetest` (see Git access). | W2 |
| `internal/gitcred` | The seam `gitcred.Credential` (the password of a git remote for one run), with the implementations `passwordfile` and `forgeapp` (the GitHub App exchange of GitHub App credential), and its suite `credtest`. | W2 |
| `internal/mirror` | The mirror (see Mirror): trigger intake, the workflow steps, GitHub App credential, seed. `internal/state/sqlite` holds the state of ward (see State store). `internal/state/memory` is the in-memory store with the same interfaces. | W2, W3, W4 |
| `internal/syncer` | The seam for the git work and the clone cache of the mirror (see Git access). `gitsyncer` runs the git binary, `fakesyncer` keeps a commit graph in memory, and `syncertest` is the suite of both. |
| `internal/mottegrant` | Signs every grant that ward sends to motte: one minute of life, on the wall clock (see Land, step 4, and Dispatch). | W6 |
| `internal/telemetry` | OTLP export of traces and metrics. | W2 |
| `majorcontext/tools` (`tool` directives of `go.mod`) | Repository tooling that ward shares with other repositories and runs with `go tool`: `leaklint` (denylist scan), `testtime` (test time budget, enforced in CI's reference environment, not in the land check) and `lint` (the analyzers `wallclock` and `paralleltests`). The files `testdata/test-time-budget.txt` and `testdata/serial-tests.txt` stay in this repository. | W1 |
| `images/ward`, `charts/ward`, `.github/workflows/image.yml` | Container image, Helm chart and image release (see Release). | W3 |
| `internal/release`, `.github/workflows/release.yml` | Release of the `ward` command-line binary (see Release). | W3 |
| Change requests, review, merge queue, CI orchestration, import host | See Planned work. | Not built |

ward imports the public packages of motte: `api` (wire types), `grant` (to sign the grants that ward sends to motte), `signing` (the keys that sign grants and tokens) and `client` (the HTTP client). It never imports an internal package of motte. Tests also import `testserver` and `meta` of motte.

## Dependency direction

```
UI or caller --> ward --> motte
                   |
                   +----> compute service (job API, Planned)
                   |
                   +----> external git remote (mirror push)
```

ward calls motte, and for CI jobs it calls the job API of a compute service. Nothing depends on ward except a UI or a caller that renders or drives its API. motte never calls ward as a dependency: a motte subscription delivers events to a receiver URL, and the receiver is a route of ward that motte knows only as text.

## Service

`cmd/ward` reads its configuration from the environment:

| Variable | Meaning |
|---|---|
| `WARD_LISTEN` | Listen address. Default `:8080`. |
| `WARD_DATA_DIR` | Directory of the clone cache. Required. |
| `WARD_MOTTE_URL` | Base URL of motte. Required. |
| `WARD_MOTTE_KID` | `kid` that ward puts in the grants that it signs. Required. |
| `WARD_MOTTE_KEY_FILE` | Path of the file that holds the private key that signs those grants: a PKCS#8 PEM block of an ML-DSA-65 private key. The service refuses to start on any other key. Required. |
| `WARD_PUBLIC_URL` | Base URL under which motte reaches ward. The receiver URL is this value plus `/v1/hooks/motte`. Required when a mirror is configured. |
| `WARD_HOOK_SECRET_FILE` | Path of the file that holds the subscription secret (16 to 256 bytes, with a final line break removed). Required when a mirror is configured. |
| `WARD_TRUSTED_KEYS` | JSON list of `{"kid","key","scopes"}` for caller tokens. `key` is the standard base64 of a raw ML-DSA-65 public key of 1952 bytes. The service refuses to start on any other key. `scopes` holds only `read`, `operator`, `land`, `check` and `runner`. The service refuses to start on any other scope text. |
| `WARD_OIDC_ISSUER` | Optional. The exact `iss` claim of an OIDC issuer. Turns on OIDC identities on the land routes (see Human identity). Off by default. |
| `WARD_OIDC_AUDIENCE` | The `aud` claim. Required with the issuer. |
| `WARD_OIDC_RULES` | JSON list of `{"principals","repos"}`. A principal is a claim value (an email by default) or `@domain`. `repos` holds repository texts. Required with the issuer. |
| `WARD_OIDC_KEYS_URL` | Optional. Address of the key set. Default: the `jwks_uri` of `<issuer>/.well-known/openid-configuration`. |
| `WARD_OIDC_HEADER` | Optional. Header that carries the JWT. Default `Authorization` (a Bearer token, or the password of Basic). Any other header carries the bare JWT. |
| `WARD_OIDC_CLAIM` | Optional. Claim that the rules match. Default `email`. |
| `WARD_OIDC_ALGS` | Optional. Comma-separated algorithms from `RS256`, `RS384`, `RS512`, `ES256`, `ES384`. Default `RS256`. |
| `WARD_TLS_CERT`, `WARD_TLS_KEY` | Optional. PEM files. When both are set ward serves TLS itself. When neither is set it serves plain HTTP for a reverse proxy, a tunnel or a local run. One without the other is an error. |
| `WARD_MIRRORS` | JSON list of mirror entries (see Mirror, Configuration). Optional. |
| `WARD_RUNNERS` | JSON list of runner entries (see Checks, Runner and Dispatch). Optional. A repository with a check file and no runner fails each land onto that ref with `land_invalid`. |
| `WARD_REQUIRED_CHECKS` | JSON list `[{"repo","ref","checks"}]`. `ref` is a stored ref name or a prefix that ends in `*`, as in `WARD_LAND_REFS`, and `checks` lists check names. ward refuses a land of `repo` onto a matching ref with `required_check_missing` when the check file that judges the land has no check of one of the names (see Land, step 1 and 3). Optional; empty or absent requires nothing. A list that is not valid JSON, an unknown field, an entry without a `repo`, a valid `ref` or a non-empty `checks`, or an invalid check name refuses the start. |
| `WARD_LAND_REFS` | Comma-separated ref patterns that a land may name: a stored ref name, or a prefix that ends in `*`. Default `main`. |
| `WARD_GITHUB_API_URL` | Base URL of the GitHub API for the GitHub App credential. An `http` or `https` URL. Default `https://api.github.com`. |
| `WARD_STATE_FILE` | Path of the SQLite file of the state store. Default `WARD_DATA_DIR/state.db`. |
| `WARD_CLONE_DISK_BUDGET` | Bytes that the clone cache may use. Default 20 GiB. |
| `WARD_CLONE_IDLE_TTL` | Idle time after which a clone is deleted, as a Go duration. Default `168h`. |
| `WARD_SEED_MAX_OBJECTS` | Most objects that one push of a seed may add (see Seed). Default 50000. |
| `WARD_SEED_MAX_BYTES` | Most packed bytes that one push of a seed may add. Default 33554432 (32 MiB). |
| `WARD_SEED_MAX_INFLATED_BYTES` | Most bytes of whole objects (the sum of the object sizes) that one push of a seed may add. Default 33554432 (32 MiB). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Optional. Enables OTLP export of traces and metrics. The standard `OTEL_*` variables set the headers, the service name (default `ward`), the sampler and the metric interval (`OTEL_METRIC_EXPORT_INTERVAL`). |
| `GIT_SSL_CAINFO` | Optional. ward passes it to git, so that git trusts a private certificate authority of a remote. |

The key of `WARD_MOTTE_KEY_FILE` must be a trusted key of motte (`MOTTE_TRUSTED_KEYS` of motte) with the scopes `operator` and `read`. The land (see Land) and the seed (see Seed) also need the scope `merge`, so that key must hold `operator`, `read` and `merge`.

`GET /health` answers 200. `GET /ready` answers 200 while the state store answers a ping. `GET /metrics` serves Prometheus metrics. These routes need no token. A path or method that no route serves answers 404 `not_found` or 405 `method_not_allowed` in the error envelope.

The HTTP server reads the request header within 10 seconds, refuses a header of more than 128 KiB with 431, and closes a connection that is idle for 2 minutes. A route that reads a body before it knows the caller, `POST /v1/lands` and the hook receiver, reads it within 10 seconds.

The state store keeps all the state of ward: the mirror state (see Mirror, State), the check requests, results and leases, the lands and the user tokens. It is a transactional store behind the interfaces `mirror.Store`, `check.Store`, `land.Store` and `usertoken.Store`. The backend is SQLite, through a pure-Go driver, so the binary needs no cgo. It runs in WAL mode with `synchronous` FULL on one connection, and each write is one transaction. It keeps temporary files, such as the statement journal of a migration, in memory (`temp_store` MEMORY), because a container with a read-only root has no writable temp directory. The table `schema_migrations` lists the versions that the file has applied. `Open` applies each migration that the file lacks, in one transaction for each, so a file that an earlier release made opens and migrates in place; it refuses a file that has a version that the release does not know. The first migration creates the baseline tables and an index on `check_requests (open)`. Migration 5 adds the tables `wants` and `want_versions` and the column `reset_epoch` of `service` and `mirrors`, and migration 6 adds the column `tag` of `wants`. A land that ended and a check request that closed carry the time of that event. `Prune(before)` deletes the lands that ended and the check requests that closed before `before`, and the leases that expired before `before` and belong to no open request. The server runs it every hour with `before` set to 30 days ago. A row that existed when a file migrated to version 2 counts as ended at that time. `WARD_STATE_FILE` should name a durable path: the clone cache may be lost, but the state should not be. When no mirror is configured, `/v1/mirrors` lists none and the hook routes answer 404 `not_found`.

## Caller token

A caller token has the same encoding as a motte grant: `wd1.<base64url payload>.<base64url signature>`, with a signature over the base64url payload text and no padding. The payload is JSON. A token is at most 32 KiB. The algorithm is the one of the trusted key that `kid` names, never a field of the token. A signature is ML-DSA-65 and covers the payload under the context `ward-token-v1`; any other signature fails verification. `ward keygen --public FILE` writes a new ML-DSA-65 private key as PKCS#8 PEM to standard output, which it refuses to do to a terminal, and the public key for `WARD_TRUSTED_KEYS` to FILE. A key is rotated by trusting a new `kid`, switching the issuer to it and removing the old `kid` after the longest lifetime of a token; a runner `kid` is also changed in `kids`.

| Claim | Meaning |
|---|---|
| `kid` | Key identifier. The verifier selects the public key by `kid`. |
| `scope` | `read`, `operator`, `land`, `check` or `runner`. |
| `repo` | Repository text of motte. Required for `read`, `land` and `check`. |
| `subject` | The caller identity, for logs and traces only. It grants nothing. |
| `exp` | Expiry as Unix seconds. A token is valid while `now < exp`. |

`read` names one repository and may read its mirror status. `operator` may read every status and may trigger a repair. `land` names one repository and may land a branch of it and read its lands (see Land); it reads no status. `check` names one repository and may post check results of it (see Checks); it does nothing else. `runner` names no repository: it identifies a pull runner by its `kid` and may poll for a lease and renew it (see Dispatch). The repositories of a `runner` token come from the `kids` of the `WARD_RUNNERS` entries, never from the token. The verifier holds only public keys, each with a set of allowed scopes. Every rejection answers 401 `unauthorized` with the same body, and the response never carries the token. ward takes the repository from the token, never from an unchecked request field. The bearer authenticator refuses with `token.ErrToken` a nonempty requested repository that differs from the repository of the verified claims, and for an empty requested repository it gives the claims of the token.

## Human identity

A person lands with no caller token in one of two ways, and neither needs a vendor. Each is an `identity.Authenticator`, tried after the caller token. A human identity gives only the scope `land` on a listed repository, with the principal as `subject`. It reads no status, posts no check result, triggers no repair, mints no token and never gets a grant of motte. ward lands with its own `merge` grant, so `main` stays land-only.

Only `POST /v1/lands` and `GET /v1/lands/{id}` accept a human identity. The repository is the `repo` of the body, or the repository of the land that `{id}` names. An unknown `id` answers 401 for a human identity, so an id is no oracle.

OIDC identity (`internal/identity/oidc`). ward verifies a JWT from the issuer of `WARD_OIDC_ISSUER` and trusts no header that is not a valid JWT.

- The JWT must use an algorithm of `WARD_OIDC_ALGS`, be signed by a key of the key set (a request fetches the key set when the cache is 45 minutes old, and a `kid` that the cache does not hold causes a fetch too, at most one fetch a minute and one at a time; a request never waits for a fetch when the cache holds its `kid`, and a failed fetch keeps the cached keys in use until they are 75 minutes past the last good fetch, and then they are refused), with `iss` equal to the issuer, `aud` holding the audience, `now < exp`, `nbf <= now` and a non-empty value in the claim `WARD_OIDC_CLAIM`. When that claim is `email`, a JWT whose `email_verified` is present and is not `true` or the string `"true"` is refused, `null` and any other type included; a JWT without `email_verified` is accepted, because an identity-aware proxy such as Cloudflare Access signs none. Any failure answers 401 `unauthorized`.
- A rule of `WARD_OIDC_RULES` lists the principals that may land on each repository. No matching rule answers 401. The match ignores case for the claim `email` and is exact for any other claim.
- An identity-aware proxy that signs a JWT in its own header is one configuration of the same verifier: set `WARD_OIDC_HEADER`, `WARD_OIDC_ISSUER`, `WARD_OIDC_AUDIENCE` and `WARD_OIDC_KEYS_URL` to its values. For Cloudflare Access the header is `Cf-Access-Jwt-Assertion`, the issuer is `https://<team>.cloudflareaccess.com` and the key set is at `https://<team>.cloudflareaccess.com/cdn-cgi/access/certs`.

Per-user tokens (`internal/identity/usertoken`). They need no issuer. An operator issues one with `POST /v1/tokens` and `{principal, scope, repos, ttl_seconds}`, or with `ward token create --principal P [--scope land] --repo R [--repo R]... [--ttl D]`. `scope` is `land` and `repos` holds at least one repository. Only a signed caller token with the scope `operator` reaches the three token routes: a human identity, and any other token, cannot issue, list or revoke.

- A token is `wdu_` and 43 characters of base64url from 32 random bytes. The answer 201 `{token, user_token}` shows it once. The state store keeps the SHA-256 hex of it with the ID `ut_<16 hex>`, the principal, the scope, the repositories, the creation time, the expiry and the revocation time (table `user_tokens`, created with the other tables at open).
- `GET /v1/tokens` lists the records, newest first, with no token text. `DELETE /v1/tokens/{id}` revokes and answers 204, or 404 `not_found` for an unknown ID. A repeat keeps the first revocation time.
- A token is accepted as `Authorization: Bearer <token>` or as the password of HTTP Basic. A token that is unknown, revoked, past its expiry or not listed for the repository answers 401.
- `ward token list` and `ward token revoke ID` call `GET /v1/tokens` and `DELETE /v1/tokens/{id}`. The commands read `WARD_URL` and an operator token from `WARD_TOKEN`, or sign one with `WARD_KEY_FILE` and `WARD_KID`.

`ward login` runs the OAuth device authorization flow (RFC 8628) against `WARD_OIDC_ISSUER` with the client `WARD_OIDC_CLIENT_ID`. It reads the endpoints from the discovery document, polls the token endpoint with `slow_down` and `authorization_pending` handled, and saves the ID token (else the access token) in `<user config dir>/ward/login.json` with mode 0600. `ward login --print` prints it. `ward land` uses it when `WARD_TOKEN` and the key file are unset. Behind an identity-aware proxy, `ward land` sends `WARD_ACCESS_TOKEN` in the header `WARD_ACCESS_HEADER` (default `cf-access-token`, the header that Cloudflare Access reads), and the proxy then sends the signed JWT to ward. With only `WARD_ACCESS_TOKEN` set, `ward land` sends no `Authorization` header.

The local loop of a person needs no identity provider, no tunnel and no box: an operator token, `ward token create`, plain `git` with the token as the password, `ward check` and `ward land` (see README, Developing ward). ward serves TLS itself when `WARD_TLS_CERT` and `WARD_TLS_KEY` are set, and no code assumes a proxy or a tunnel.

## Errors

The error body is `{"error":{"code","message","details"}}`; `details` is `null` when the error has none, in a response and in the `error` of a land alike. The package `wardapi` defines the body and the codes. Codes: `unauthorized` (401), `forbidden` (403), `not_found` (404), `invalid_body` (400), `method_not_allowed` (405), `internal_error` (500), `land_conflict` (409, with `details.paths`), `land_invalid` (400) and `land_timeout` (504). A land that fails in the queue carries one of these codes, or `check_failed`, `required_check_missing` or `land_stale`, in its `error` (see Land). A panic in a handler is logged with its stack and answers 500 `internal_error` when the handler sent no status yet.

## Mirror

The mirror is the first feature. It keeps a one-way mirror from a motte repository to an external git remote, such as a hosted git service. It is for repositories where motte is the source of truth. The remote is a copy: ward overwrites whatever it holds under a mirrored name.

### Why a mirror service

Pushing from each workspace has these faults:

- A workspace holds a partial clone. A push from it needs a transport repository, and it fetches missing blobs from a promisor while it packs.
- Each workspace needs the credential of the remote.
- Each workspace retries on its own, and a workspace that stops before the push succeeds leaves the remote behind.

The mirror removes all three. It pushes from one full clone that ward owns, with one credential in one place, and it retries from durable state. A workspace only writes to motte.

### Configuration

`WARD_MIRRORS` is a JSON list. An entry has these fields:

| Field | Meaning |
|---|---|
| `name` | Unique name of the mirror. It keys the state. 1 to 64 characters of `a-z 0-9 -`. |
| `repo` | Repository text of motte, as in the `repo` claim of a grant. |
| `remote` | HTTPS URL of the remote repository. It holds no user information. The service refuses to start otherwise. |
| `refs` | Non-empty list of ref patterns. See Which refs. |
| `username` | User name for HTTP Basic on the remote. Optional. Default `x-access-token`. |
| `credential_file` | Path of a file that holds the password or token of the remote. Required unless `github_app` is set, and then it must be absent. |
| `github_app` | Optional object `{app_id, installation_id, key_file}`. Makes a GitHub App installation the credential (see GitHub App credential). It excludes `credential_file` and `username`. |
| `prune_unknown` | Optional. Default false. See Reconcile. |
| `seed` | Optional. Default false. When true, ward copies the remote into an unseeded motte repository at the first start of the mirror (see Seed). |

Two entries may name the same `repo`. They share one clone and have separate state, a separate remote and separate failures. ward resolves `WARD_DATA_DIR`, `WARD_STATE_FILE` and each `credential_file` and `github_app.key_file` to absolute paths at start, because git runs with the clone as its working directory. The service refuses to start on a path that it cannot resolve, on a `name` that repeats, a `refs` list that is empty or has an invalid pattern, or an unreadable `credential_file`, or a `github_app` with an `app_id` or `installation_id` that is not positive or a `key_file` that is not a PEM RSA private key. ward reads the credential file at each push, so a rotated credential applies to the next push with no restart.

### GitHub App credential

The seam `gitcred.Credential` has one method, `Use`, which returns the credential of one git run and a function that removes the file that `Use` made. `passwordfile` returns the user and the file of the entry and removes nothing. `forgeapp` is this section. `credtest.Run` checks that the file holds the secret for the user, that the release function removes only what `Use` made, and that two runs do not share a file. A failure to get a credential is a `gitcred.Error` with a kind: local, unreachable or auth.

With `github_app`, ward gets the password for the remote from a GitHub App installation instead of a file. The user name is `x-access-token`.

1. ward signs an app JWT with the RSA private key of `key_file` (PKCS#1 or PKCS#8 PEM), algorithm RS256. `iss` is the app id as text, `iat` is 60 seconds before now and `exp` is 9 minutes after now. ward reads the key file at each exchange, so a rotated key applies with no restart.
2. ward sends `POST {api}/app/installations/{installation_id}/access_tokens` with `Authorization: Bearer <JWT>`, where `{api}` is `WARD_GITHUB_API_URL`. It follows no redirect. It reads `token` and `expires_at` from the answer.
3. ward keeps the token in memory, one for each mirror, until 5 minutes before `expires_at`, by the injected clock. It exchanges again on demand, when a push, a stale re-check or a Reconcile of that mirror needs a token and the cached one is too old. It starts no timer for this.
4. For one git run, ward writes the token to a mode 0600 file in `WARD_DATA_DIR`, passes that file as `WARD_ASKPASS_FILE` (see Git access) and removes it when the run ends.

A 401 or 403 from the token endpoint is the failure class `remote_auth`. A network failure, a timeout, any other status or an answer that holds no token is `remote_unreachable`. A key file that cannot be used is `local`. The failure follows Failure and backoff, so a failure shows in the status of the refs. A message and a log line never hold the token, the JWT or the key.

### Which refs

A pattern has the rule of motte protected refs: a ref name, or a prefix that ends in `*`. `release/*` matches every ref that starts with `release/`, and `*` matches every ref. A pattern matches the stored ref name of motte. A list has at most 100 patterns.

A stored ref name maps to the git ref name that git clients see (see Git smart HTTP of motte): `main` is `refs/heads/main`, and a stored name that starts with `refs/` has that name. The mirror pushes to the same git ref name on the remote. A stored name under `refs/heads/` has no git name and is never mirrored.

Only branches and tags are mirrored. In motte, a branch is a stored name that is bare, that is, does not start with `refs/`, and a tag is a stored name under `refs/tags/`. Every other stored name, such as `refs/pull/<n>/head`, `refs/changes/...` or `refs/notes/...`, is never created, changed or deleted on the remote, whatever the patterns say. A pattern only filters within the branches and tags, so `*` matches every branch and every tag. Reconcile, the remote listing and the seed ignore every other name on both sides.

A ref that no pattern matches is never created, changed or deleted on the remote. ward does not set the default branch of the remote.

### Triggers

A trigger says that one ref of one repository may have changed. The mirror reads the real value of the ref when it acts on a trigger. It never trusts the `old` or `new` of an event. Three sources produce triggers, and they produce the same record, so a repeat is harmless:

- Delivery: motte delivers each ref event to `POST /v1/hooks/motte` (see Ref events of motte).
- Catch-up: ward reads `GET /v1/events` and makes a trigger of each event. See Catch-up.
- Reconcile: ward makes a trigger of each ref that needs one. See Reconcile.

ward has no timer that starts a poll or a check. The only waits are the retry backoff of a failed action (see Failure and backoff). Every read of motte or of the remote starts from an event, a start of the process, a stale rejection or an operator request.

Delivery. At start, ward lists `GET /v1/subscriptions`. If no subscription has its receiver URL and the `id` that the state store holds, ward deletes any subscription that has the receiver URL (the state was lost) and registers one with `POST /v1/subscriptions` and `{url, secret}`. It sets no `repo` filter, so one subscription serves every mirror, and the events of a partition reach the receiver with no gap that a filter would make. It keeps the subscription `id` in the state store. It keeps the `cursor` of the answer as `events_cursor` only when the state store holds none, so a catch-up still reads the events that a deleted subscription would have delivered. The code of motte seeds the cursors of a new subscription with the newest `seq` of every partition, so the subscription carries no history, and the first event that it delivers in a partition has the `seq` after that head.

The receiver does these steps:

1. Read the body, at most 64 KiB and within 10 seconds. A larger body, a body that does not arrive in time and a body that cannot be read answer 400 `invalid_body`.
2. Compute `sha256=` and the lowercase hex HMAC-SHA256 of the exact body under the secret, and compare it with `X-Motte-Signature` in constant time. A difference answers 401 `unauthorized` and stores nothing.
3. Decode the event. A body that is not an event answers 400 `invalid_body`. Compare its `seq` with `last_seq` of its partition in the state store (see State). A partition with no stored `last_seq` has no baseline: the first event sets it and starts no catch-up.
   - `seq` equal to `last_seq` + 1: in order.
   - `seq` at or below `last_seq`: a repeat. Answer 204 and store nothing.
   - `seq` above `last_seq` + 1: a gap. Store the event as in step 4, and mark the partition for a catch-up (see Catch-up).
4. If `repo` and `ref` match a mirror entry, record the trigger of each matching mirror, one transaction for each mirror. Then, in a transaction of its own, set `last_seq` of the partition. Then answer 204. If a write fails, answer 500. The trigger comes first, so a failure between the two writes leaves `last_seq` behind, motte delivers the event again, and the trigger that exists is the same record. An event that matches no mirror entry still moves `last_seq`, and it answers 204. Any other answer would stall the partition of motte.

The receiver answers before any git work. A slow push of one ref would otherwise block motte from delivering every other ref of its partition, because motte sends no later event of a partition before it gets a 2xx for the earlier one. motte delivers at least once and in `seq` order in a partition, so a gap shows that ward lost state, for example a restore of the state store from a backup, or that motte lost events.

### Catch-up

Catch-up reads `GET /v1/events?cursor=C&limit=1000` with an `operator` grant, from the `events_cursor` that the state store holds, and repeats until a page has no events. The cursor is opaque, so ward passes it unchanged. For each page, ward records the triggers of the events that match a mirror entry, one transaction for each mirror. Then, in a transaction of its own, it records the new `events_cursor` and `last_seq` of each partition from the events that it reads, if that is higher than the stored value. The triggers come first, so a failure between the two writes reads the page again and makes the same triggers. After the last page, the stored cursor is the head of motte at that read.

Catch-up runs only in these cases:

- At start, so ward finds the events that committed while it was down.
- When the receiver finds a gap in a partition. A catch-up for a gap reads from the stored `events_cursor`, which is at or before the last event that ward recorded in every partition, so it passes the gap. It also reads events that delivery already recorded, and those make triggers that exist. A catch-up that is already running covers a new gap that it has not passed yet, and a gap that it has passed needs no second run.

While ward is down, motte keeps its events (14 days by default, see Retention of motte) and retries delivery with a backoff of at most 5 minutes, so a short outage needs the catch-up of the start and little more.

An answer of 410 `vcs_events_pruned` means that the stored cursor fell below the retention floor and the events between are lost. An answer of 400 `invalid_body` means that the cursor is ahead of the head of motte, which happens when motte lost state. In both cases ward does a full Reset:

1. Delete its subscription at motte, if it has one, with `DELETE /v1/subscriptions/{id}`.
2. Register a new subscription, and store its `id` and `cursor` as the `events_cursor`. Clear `last_seq` of every partition.
3. Reconcile every mirror.

If a step of start, catch-up or Reset fails because motte or the network failed, ward retries it with the backoff of Failure and backoff, and the process keeps serving. If the store fails when ward writes the first want of the mirror or starts its driver, ward stops with an error and does not serve. A store failure in a later step of the initialization is retried with the same backoff while ward serves. Step 2 comes before step 3, so an event that commits after the new subscription is not lost. A subscription whose own cursor fell below the floor stops delivering, and the log of motte names the error. ward has no timer, so it finds this at the next start, because its subscription is missing or its catch-up fails, or because an operator sees `ward_mirror_lag_seconds` grow and calls `POST /v1/hooks/motte/reset`, which answers 202 and does a Reset. That route needs an `operator` token.

### Reconcile

Reconcile makes a trigger of every ref of a mirror that may differ. It reads the stored refs of motte with `GET /v1/vcs/refs`, which answers `{"refs":[{name, commit, generation}]}` for the repository of the grant, and it keeps the refs that a pattern matches. It adds every ref of the mirror state that motte no longer lists, so the delete reaches the remote. It lists the remote refs with `git ls-remote`, and for each ref that a pattern matches and that motte does not list:

- With `prune_unknown` false, it leaves the ref alone.
- With `prune_unknown` true, it makes a trigger for it, and the action deletes it.

For each remote ref that a pattern matches, Reconcile also sets `pushed` in the state to the remote tip, or to empty when the ref is absent, so the next push compares with what the remote holds (see Action on a ref).

A failed Reconcile leaves the mirror unreconciled and retries with the same backoff. The worker acts on dirty refs in the meantime. Reconcile runs only in these cases:

- At the first start of a mirror, that is when the state store has no record of its name.
- After a Reset.
- On the request of an operator: `POST /v1/mirrors/{name}/reconcile`. The request is stored as a Want, so it stays until a run of the mirror does the Reconcile, also across a restart.
- For one ref, when a push to the remote is refused as stale because the remote moved outside ward (see Action on a ref).

ward never compares the remote with the state on a timer. A change that someone makes on the remote outside ward stays until the next push of that ref, which the lease catches, or until an operator reconciles.

### Seed

A seed moves the source of truth of a repository from the remote into motte. motte creates a native repository with one ref, `main`, at a root commit with an empty tree. A seed copies the whole history of the remote into that repository once. After it, the mirror runs in its normal direction.

When a seed runs. A seed runs only for a mirror with `seed` true. It runs before the first Reconcile of the mirror, when the state store has no record of the mirror name, and it resumes at a start when the seed record is `started`. It never runs when the seed record is `done`. A run of the mirror derives this from the state store before it acts. A run whose seed is wanted does no Reconcile and no push to the remote until the seed is `done`, whatever dirty refs, pending Reconcile requests or events the state holds. A mirror that the state store already knows and that has no seed record never seeds, so a later `seed` true changes nothing.

Unseeded. A motte repository is unseeded when `GET /v1/vcs/refs` lists exactly one ref, `main`, and its commit has no parent (the object of the commit holds no `parent` line) and its tree is the empty tree (`GET /v1/vcs/commits/{sha}` answers the tree `4b825dc642cb6eb9a060e54bf8d69288fbee4904`). A seed of a repository that is not unseeded, with no seed record, is refused: ward writes nothing to motte or to the remote, the mirror state is `seed_refused` with a log line that says why, and the mirror does no work until the configuration or the repository changes and ward restarts. ward never overwrites a repository of motte from a remote.

Steps.

1. Set the seed record to `started` and the mirror state to `seeding`.
2. List the remote refs with `git ls-remote`. Fetch every branch (`refs/heads/*`, stored as a bare name) and tag (`refs/tags/*`) that a pattern matches (see Which refs) into the clone as `refs/mirror/<git ref name>`, with the credential of the mirror (a file or a GitHub App token), in batches of 200 refspecs.
3. Order the refs by the commit time of their tip, oldest first, then by name. For each ref, push to motte over git smart HTTP with a `merge` grant that names, in `refs`, only the stored name of that ref (see Git access for the life of a grant). `main` has a lease on the commit that motte holds (`--force-with-lease=refs/heads/main:<root>`), and every other ref has a lease on absence, so it is a create. A ref that motte already holds at the tip is skipped, which makes a resumed seed repeat nothing.
4. Set the seed record to `done`, remove the mirror state `seeding`, count the seed and request a Reconcile. Reconcile finds motte and the remote equal.

A seed copies no other ref of the remote, such as `refs/pull/*`.

A failed step retries with the backoff of Failure and backoff, with the mirror in the state `seeding`. A retry continues where the failed run stopped, and it writes only refs that ward wrote.

Expected values. The state store holds, for each ref of the seed, the value that ward expects motte to hold: `commit`, the last value that ward wrote or found (empty for a ref that must be absent), and `next`, the value of a push that is under way and may have landed. The seed records `main` at the root commit when it starts. Before each push it records `next`, and after the push it records the value as `commit`. At each attempt, before any push, ward compares every ref of motte with these values. A ref that motte holds with a value that is neither `commit` nor `next`, a ref that has no record, or a recorded ref that motte lost, ends the seed as `seed_refused`. The status message names the ref. ward never overwrites a ref of motte that it did not write, and each push has a lease on the value that it expects.

Chunks. A push to motte has limits (see Git smart HTTP of motte): a body of 64 MiB and a pack of 100000 objects. motte also limits the inflated data of a pack (64 MiB). ward keeps each push under `WARD_SEED_MAX_OBJECTS` objects, `WARD_SEED_MAX_BYTES` packed bytes and `WARD_SEED_MAX_INFLATED_BYTES` bytes of whole objects, which default to half of those limits. For one ref, ward lists the commits of its first-parent history that no commit that motte holds reaches. It measures a push with `git rev-list --objects` as the objects, the packed bytes and the sum of the object sizes (`git cat-file --batch-check`) of the commit that no earlier push reaches. It pushes the newest first-parent commit that fits, then repeats from there, so each push moves the ref forward by a fast-forward and holds the objects that the commit reaches through all its parents. The planner finds each commit with a binary search, because the cost grows with the commit. The final push is the tip itself, and an annotated tag object follows its commit. A single commit that does not fit alone is pushed alone, and motte decides. A ref therefore shows intermediate commits in motte while its seed runs, and an event of motte follows each push.

Seed cleanup. An earlier version of ward seeded refs that are not branches or tags. Each run of a mirror, before its seed and its pushes, does this for a mirror that has a seed record and no cleanup record: ward reads the refs of motte and, for each ref of the seed record that is not mirrorable (see Which refs), deletes it from motte with a push under a `merge` grant that names only the refs that the push deletes (at most 64 for each push) and a lease on the value that motte holds. It deletes a ref only when that value is the `commit` or the `next` of the seed record. It skips and logs a ref that motte holds at another value, and a ref that the seed record does not list, so it never deletes a ref that ward did not write. Then, in one transaction, it removes those refs from the seed record and from the ref state of the mirror, and records the cleanup, so the cleanup runs once. A failed cleanup stores the Want `cleanup` and retries with the backoff of Failure and backoff, and the mirror does no other work until it succeeds.

The mirror does no push to the remote while it seeds, and a ref event that arrives during the seed is a trigger that a run of the mirror acts on after it. A seed is one run, so it holds the other mirrors of its repository until it ends or fails. A refused seed stores the Want `seed_refused` with its reason, which shows as the state `seed_refused`. The Want holds in `tag` the version of the service Want `boot` that the start made. A start increments that version, and the next run of the mirror deletes a Want from an older start. So only a start clears it, so the mirror does no work until the configuration or the repository changes and ward restarts.

### State

The state store holds these records:

| Record | Fields |
|---|---|
| Service | `subscription_id`, `events_cursor`, `reset_epoch`, and `last_seq` for each partition (0 to 63). |
| Mirror | `name`, `reset_epoch`, set when the first Reconcile of the mirror ends. |
| Seed | `mirror`, `state` (`started` or `done`), for each ref of the seed `commit` and `next`, and the cleanup record (see Seed). |
| Ref of a mirror | `mirror`, `ref` (stored name), `last_partition`, `last_seq`, `dirty` (boolean), `version`, `dirty_since`, `pushed` (commit, empty, or unset), `attempts`, `next_attempt`, `failure` (class, or empty), `message`, `failure_since`, `pushed_at`. |
| Want | `scope` (empty for the service, else a mirror name), `kind`, `version`, `attempts`, `next_at`, `message`, `tag`. See below. |

A Want is a stored request for work: the service kinds are `init`, `boot`, `catchup` and `reset`, and the mirror kinds are `reconcile`, `seed`, `seed_refused`, and `cleanup`. A request gives the Want a new version, which the store never uses twice in one scope, and clears `attempts` and `next_at`. A store call that records a failed run or clears a Want names the version that the run read and changes the Want only when it is still that version, so a request that arrived during the run stays. A `seed` row has version 0 and holds the retry state of a failed seed. A write of an older run cannot undo a newer one, because the driver ends a run that lost its right to run before another run starts, and the store writes of the ended run do not apply (see Durable work). The versions guard only a request that arrives during a run. A step writes only the records of its own key and reads the records of other keys, except through an ingress operation (see Durable work). The catch-up of the service writes the triggers of a mirror through the ingress `Triggers`. A Reset writes the service record only: the subscription, the cursor, `last_seq`, and `reset_epoch`, which it increments, and it clears its Want in the same transaction. A mirror stores the `reset_epoch` at which its last Reconcile ran, in the transaction of that Reconcile, so a mirror whose epoch is older than the service epoch needs a Reconcile. A finished seed and a Reconcile write the records of their mirror in one transaction. A new store holds no Want.

A trigger sets `dirty` on the ref record, increments `version`, sets `dirty_since` when the ref was clean, sets `next_attempt` to now, and updates `last_partition` and `last_seq` of the ref record when its event is newer, by `seq` in one partition. `pushed` is unset until a push or a Reconcile gives it a value, and an empty value means that the ref is absent on the remote. A worker clears `dirty` only in the transaction that records a push result, and only when `version` is the value that the worker read before it read the ref, so no trigger arrived since. A trigger that arrives during a push therefore leaves the ref dirty, and the worker acts again. The state is small and holds no secret. The clone cache is not state: ward can lose all of it.

### Action on a ref

A worker acts on one dirty ref as follows:

1. Read the ref from motte with `GET /v1/vcs/refs/{name...}` and a `read` grant (see Git access). A 404 `vcs_not_found` means the ref is deleted, and the target is deletion.
2. If the target is a commit, make sure that the clone holds it. See Clone.
3. Push to the remote with a lease on the value that ward last pushed (`--force-with-lease=<git ref name>:<pushed>`, and an empty `pushed` means that the ref must be absent). For a commit, push `<commit>:<git ref name>` when a lease applies, and `+<commit>:<git ref name>` when none applies. A non-fast-forward move is a normal case, because agents rewrite history, and the mirror copies the ref exactly: git accepts a non-fast-forward update when the lease holds, and a leading `+` would make git ignore the lease. For a deletion, push `:<git ref name>`. A remote that says the ref does not exist is a success. A ref whose `pushed` is unset is pushed with no lease. A ref that motte maps to no git name is never acted on.
4. If the remote refuses the push as stale, the remote ref is not at `pushed`: someone moved it outside ward. ward then reconciles that ref. It reads the remote tip with `git ls-remote`, records it as `pushed`, and acts again at once with no wait. If the second push is refused as stale too, the failure is `remote_rejected` and the backoff applies.
5. On success, record `pushed` (the commit, or empty for a deletion) and `pushed_at`, clear `failure` and `attempts`, and clear `dirty` as State describes.

Every push is idempotent. Pushing a commit that the remote ref already holds changes nothing, and so does deleting a missing ref. A repeat of any step after a crash is therefore safe. This gives at-least-once pushes with no duplicate effect.

Ordering. One run at a time acts on a repository (see Mirror workflows), so two pushes of one ref never run together. Because step 1 reads the current ref, a later push never installs an older commit than an earlier push, whatever the order of the triggers. The order of the events of one ref is also fixed by motte: they share a partition and follow commit order. The mirror needs no order between two refs and assumes none. A worker takes the dirty refs of one repository together and sends them in one `git push` with one refspec for each ref. `gitbin` splits the refs into several pushes, in order, when one push would hold more than 1000 refs or about 128 KiB of arguments, so the number of due refs never passes the argument limit of the system. Git reports the result of each ref, and the worker records each result alone. The push is not atomic, and a failed push fails the whole call: the refs of the earlier pushes are repeated by the next attempt, which is safe because every push is idempotent.

Read after write. A worker reads the ref from the metadata store of motte, so a read that follows an event shows that event or a later write. The route reads the row of the ref directly and answers 404 `vcs_not_found` when the row is absent. If a read shows a ref older than the event that made the trigger, the push is a repeat of an older push, and the later event, which motte also delivers, corrects it.

### Git access

The mirror lists the refs of a remote and pushes to it through the seam `gitremote.Remote` (`List` and `Push`). The implementation `gitbin` runs `git ls-remote` and `git push --porcelain` as this section says. `fakeremote` keeps the refs in memory. The suite `remotetest.Run` pushes with a lease on absence, a lease that holds, a lease that does not hold, no lease, a delete and a delete of a missing ref, and both implementations answer the same outcome for each. The seed pushes to motte through the same seam. A failed call returns a `gitremote.Error` with a `Kind` (`KindUnreachable`, `KindAuth`, `KindRejected` or `KindOther`) and `Transport`, which is true when the failure was in the network or at the other end. `gitbin` and the syncer set both from the output of git, and the mirror reads the two fields and never parses that output. `Stderr` is for logs only.

The work that needs git and a disk goes through the seam `syncer.Syncer`. It has four calls. `Push` makes sure that the private clone of a repository holds the commits of the specs, fetching them from motte, and pushes the specs to the remote. It returns one result for each ref, and it returns an error only when its context ends. A ref whose commit it cannot fetch gets a source failure and is not pushed, and the other refs of the call are pushed all the same, because a delete needs no commit. A failure of the whole call becomes the failure of each ref that has no result yet. The credential for motte is a function that the call runs only when a fetch is needed. A function cannot cross a network, so an adapter to another host keeps the function on the engine host and asks for the credential only when the other host needs a fetch. A failure to get it becomes the source failure of the updates that need a fetch, and the call still pushes the other refs. The adapter sends each result as its outcome or as its source failure with the flag that tells a network or source failure from a failure of the clone. `PushSource` pushes specs from the clone to motte, and fetches from the remote a commit that the clone lacks. `SeedPlan` lists the remote, fetches the refs that the patterns match, and returns every push of a seed in order. `Trim` bounds the clone cache. A call names no clone path, and it needs nothing from an earlier call on the same instance, so two calls may run on two instances. A credential in a call may name a file of the engine host that the git run reads, so an adapter that sends a call to another host must send the content of that file with it. The step keeps every decision: what is dirty, the leases, the classification of a failure and the records. The implementation `gitsyncer` runs the git binary over clones on the local disk, and `fakesyncer` keeps a commit graph in memory. The suite `syncertest.Run` runs the same cases on both, including a `PushSource` on an instance that never ran the `SeedPlan` of its plan.

The remote credential is a file or a GitHub App token (see GitHub App credential). ward reaches motte through git smart HTTP (see Git smart HTTP of motte) with a `read` grant. ward signs the grant with its own key: `repo` is the repository text, `scope` is `read`, and `exp` is `grant.ShortLife` (1 minute) after signing. The verifier of motte refuses a grant whose `exp` is more than `grant.MaxLife` of its scope plus 30 seconds ahead of its clock, with 401 `grant not accepted`; `MaxLife` is `grant.ShortLife` for every scope except `node` and `attach`. So ward signs every grant of motte, of every scope, with `exp` at `grant.ShortLife` after signing, takes the constant from the `grant` package of motte, and signs a new grant for each HTTP request that it makes to motte. The Go client of motte gets its grant from a function that it calls for each request. A git run makes several requests and can outlive one grant, because git sets a header once for a run. So for each git run that talks to motte, ward starts a proxy that listens on the loopback address only, under a random path that it makes for that run, and that forwards each request to `WARD_MOTTE_URL` with a new `Authorization: Bearer` header. The environment of the git process of motte sets `url.<proxy>.insteadOf` to the URL of motte (`GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_n` and `GIT_CONFIG_VALUE_n`), and the proxy ends with the run. The git routes of motte read the grant from `Authorization: Bearer` before they read the password of HTTP Basic, so ward sends the Bearer header on the first request and gets no 401 round trip. ward never gives a grant to a git process of the remote. It never puts the grant, the remote credential or a URL with user information in an argument list, a file of the clone or a log line. The remote credential reaches git through `GIT_ASKPASS`. The helper is the `ward` binary, which git runs with the prompt as its only argument. The environment variables `WARD_ASKPASS_FILE` and `WARD_ASKPASS_USER` tell it to answer the user name or the content of the credential file, so it reads the file at each push.

The URL of the repository is `<WARD_MOTTE_URL>/git/<prefix>/<path>.git`, for the repository text `<prefix>:<path>`. The seed (see Seed) pushes to motte with a `merge` grant that names only the refs of the push. For the calls to the control plane of motte (`/v1/events`, `/v1/subscriptions`) ward signs an `operator` grant. For `GET /v1/vcs/refs` it uses a `read` grant.

### Clone

The `Syncer` keeps one bare clone for each repository text under `WARD_DATA_DIR/clones/`. The clone is private to it. It is full: ward never uses `--filter`, `--depth` or `--single-branch`. A push from a partial clone would need a promisor to fetch blobs while it packs, and the remote needs every object that the pushed commit reaches. motte offers no `shallow`, `deepen` or other filter than `blob:none`, and this agrees with that.

To get a commit, a `Push` fetches it by object name: `git fetch <motte URL> <commit>`. A `want` may name any object of the repository (see Git smart HTTP of motte), and a fetch by name needs no ref, so a ref that moves again cannot make it fail. The fetch speaks protocol v2, which motte requires (`Git-Protocol: version=2`). The call then sets the local ref `refs/mirror/<git ref name>` to the commit, so that the objects stay reachable until the next push. After a deletion succeeds, the call removes that local ref.

motte sends whole objects with no deltas, so a first fetch is larger than a repacked clone. The call runs `git gc --auto` after each push.

If a git run fails in a way that is not a network, motte or remote error, such as a corrupt object, the call deletes the clone and acts again once. This is always safe, because the clone is a cache.

### Disk use and pruning

The step calls `Trim` after each push batch, and it starts no timer. `Trim` belongs to the `Syncer`: the engine never touches the disk, and it only reads the size and the over-budget flag for the metrics.

- A clone that no call uses and that was not used for `WARD_CLONE_IDLE_TTL` is deleted. A call marks a clone as used by setting the modification time of its directory. The next call fetches it again.
- When the cache uses more than `WARD_CLONE_DISK_BUDGET`, `Trim` deletes clones that no call uses, least recently used first, until it fits. A clone that a call uses is never deleted. If the budget is still exceeded, ward keeps working, reports `ward_mirror_disk_over_budget` and logs it. A ref that waits in a retry backoff may lose its clone, and the retry fetches it again.
- A clone of a repository that no configured mirror names is deleted.
- After a push that deleted a ref, the call runs `git gc --prune=now` on the clone, which frees the objects of the deleted ref.

### Failure and backoff

A failed action leaves the ref dirty, increments `attempts` and sets `next_attempt`, unless a trigger arrived since the worker read the ref: then `next_attempt` stays at the time of that trigger. The wait is 1 second, doubled after each attempt, up to 5 minutes, with random jitter of up to 20 percent. The cap holds until the action succeeds. A new trigger for the ref sets `next_attempt` to now, so fresh news is not held by an old backoff. One failing ref delays no other ref.

A failure has one class, which the status shows:

| Class | Cause |
|---|---|
| `motte` | The read of the ref or the fetch from motte failed, or motte answered 401 or 403. |
| `remote_unreachable` | The connection to the remote failed or timed out. |
| `remote_auth` | The remote refused the credential (HTTP 401 or 403 on the connection). |
| `remote_rejected` | The remote refused the ref update, such as a protected branch, a hook or a rule against force pushes or deletes. ward does not retry with a different command, because the mirror copies the ref exactly. |
| `local` | Any other failure of git or of the clone. |

The class and a short message are in the status. The message never holds a URL, a credential or a body.

### Status API

`GET /v1/mirrors` answers `{"mirrors":[...]}` with each mirror without its refs, and `GET /v1/mirrors/{name}` returns one with its refs. Both need an `operator` token. A `read` token reads `GET /v1/mirrors/{name}` only when the `repo` of the token equals the `repo` of the mirror, else 403 `forbidden`, also for a name that no mirror has. An `operator` token gets 404 `not_found` for an unknown name. The answer for a mirror:

```json
{
  "name": "...",
  "repo": "...",
  "state": "synced | pending | failing | seeding | seed_refused",
  "refs": [
    {"ref": "main", "state": "synced", "pushed": "<commit>", "pushed_at": "<RFC 3339>",
     "failure": "", "message": "", "attempts": 0, "failure_since": ""}
  ],
  "cursor": "<present only when more refs follow>"
}
```

A ref is `synced` when it is not dirty, `pending` when it is dirty with no failure, and `failing` when it has a failure class. The mirror takes the worst state of its refs. A mirror that has not finished its first Reconcile is `pending`. A mirror whose seed runs is `seeding`, and a mirror whose seed was refused is `seed_refused`; both replace the state of the refs. A refused seed adds `message`, the reason. A bad `cursor` answers 400 `invalid_body`. A list of refs has at most 1000 entries, with `?cursor=` as the opaque continuation.

`POST /v1/mirrors/{name}/reconcile` needs an `operator` token and answers 202. It makes the triggers of a Reconcile pass and returns at once.

### Observability

- Metrics, with names that start with `ward_`: `ward_mirror_pushes_total` (by mirror and result), `ward_mirror_dirty_refs` (by mirror), `ward_mirror_failing_refs` (by mirror and class), `ward_mirror_lag_seconds` (age of the oldest dirty ref, by mirror; the gauges of the state are read from the state store at each scrape), `ward_mirror_seeds_total` (by mirror and result: `seeded`, `refused` or `failed`), `ward_mirror_clone_bytes`, `ward_mirror_disk_over_budget`, `ward_hook_events_total` (by result) and `ward_http_requests_total` by route.
- Traces: OTLP, with the endpoint from the environment and no vendor in the code. Span names start with `ward.mirror.` for the work (`ward.mirror.push`, `ward.mirror.seed`, `ward.mirror.seed.push`).
- Request and land spans: each request has the span `ward.serve <route>` and continues the `traceparent` that it carries. A land has `ward.land.enqueue` under its request. The worker records a root span for each pass: `ward.land.train` (`land_id` of the first land, `size`, `queue_wait_ms`) for a train, with `ward.land.trial` (`changes`), `ward.land.checks` (`trees`, `passed`, `aborted`; the span has an error status when a check fails or the state store fails) when the ref has required checks, and one `ward.land.send` for each land call; `ward.land.resume_train` for a train whose checks a restart resumes, or `ward.land.resume` for the repeat of a stored call that a restart or a pause leaves. A land that waits for a check result records no error. Calls to motte carry the `traceparent` of the open span. A span holds no repository, ref, branch or credential, and a failed span records the Go type of the error, never its text.
- OTLP metrics: with the endpoint set, the metrics of `/metrics` also go over OTLP, with the same names and values.
- Logs: JSON. A log line never holds a grant, a token, the hook secret, a remote credential, a remote URL or an event body.
- Instrumentation is additive. It never changes behavior or errors.

### Tests

The seed contract tests use a fresh motte repository and a remote with `main`, a branch and an annotated tag. They cover: a seed that copies every matching ref, the state `seeding` while the remote answers slowly, a mirror of a new motte commit after the seed, no second seed after a restart, a refusal when motte already has history, a restart of a half-done seed that writes nothing to the remote, a refusal when a caller moved a ref of motte between attempts, a fetch with a GitHub App token, and a long ref that `WARD_SEED_MAX_OBJECTS` splits into several pushes, and compressible files that `WARD_SEED_MAX_INFLATED_BYTES` splits.

The GitHub App contract tests use a fake token endpoint that checks the signature of the JWT with the public key and the claims, and a remote that accepts only the token that the endpoint issued last as the HTTP Basic password. They cover a push with a token, the cache across pushes, a refresh after the cached token nears its expiry, and a 401 from the endpoint. Contract tests start ward against a real motte (the `testserver` package of motte, which does not run the delivery worker) and a bare git repository that `git http-backend` serves over HTTP as the remote. A test reads the ref events from `GET /v1/events` and delivers them to the receiver with a real signature, as motte would, and it can drop an event to make a gap. They cover: a push, a force push, a delete, a ref that no pattern matches, a repeated delivery, a delivery with a bad signature, a delivery with a gap in its partition, a catch-up after downtime, a Reset after a 410, a push that the lease refuses because the remote moved, and a remote that rejects a ref. Waits use the injected clock: a test that checks the backoff replaces the clock and moves it, and the other tests wait for the report of a finished unit of work, never for time.

## Checks

A check proves one property of one tree, such as "the tests pass". ward records each result as a fact about content, keyed by the tree, so a land, a branch or a rebase that reaches the same tree reuses it. ward never runs a check. A runner runs it (see Runner). The runner can be an external service or `ward runner` (see Standalone runner).

Check file. The file `.ward/checks.json` at the tip of the target ref lists the required checks of that ref. The file is HuJSON (JWCC): JSON with `//` and `/* */` comments and trailing commas. ward standardizes it to JSON, and then reads it as strict JSON. A file that is not valid HuJSON fails each land onto that ref with `land_invalid`. A comment never hides text after the object. ward reads it from the tip, never from the change, so a change cannot remove or weaken the checks that judge it. A change to the file applies to the lands after it. A land never leaves a broken file on the ref: ward reads the file of the trial commit of each land as well (see Land, step 3), and refuses a land whose file does not parse, breaks a rule, or lacks a check that `WARD_REQUIRED_CHECKS` lists, so the ref can always run its checks. A tip without the file has no required checks. ward reads the file through the file read of motte, so a tip where `.ward` or `.ward/checks.json` is not a regular file has no required checks, like a tip without the file. The format is `{"checks":[{"name","run","timeout_seconds","key"}]}`. `name` is 1 to 40 characters of `a-z 0-9 -` and is unique in the file. `run` is a non-empty list of strings: the argument vector that the runner runs at the root of the tree. `timeout_seconds` is 1 to 3600, and defaults to 1800. `key` is optional: `"tree"` (the default) or `"change"` (see Result key). Any other value fails the land with `land_invalid`, and the message says `key must be "tree" or "change"`. An unknown field, a file that does not parse, or a broken rule fails each land onto that ref with `land_invalid`, and the message names the rule. The hash of a check is the SHA-256 of its object `{"name","run","timeout_seconds"}` in that key order, with the default filled in and no spaces. The object has the member `"key":"change"` last when the check has that key, and no `key` member otherwise, so `"key":"tree"` and no `key` have the same hash and every pass that exists stays valid. A runner older than this field fails the hash check of a request for a `change` check. The JSON text has no HTML escaping.

Result key. A result belongs to the key `(repo, tree, check hash, env)`. A check with `"key":"change"` has the key `(repo, base tree, tree, check hash, env)`, where `base tree` is the tree of the `base` of the request (see Runner): ward reuses its pass only for the same starting tree and the same result tree. The state store keeps the base tree of a change key beside each request and result; a tree key keeps it empty. `tree` is the git tree ID. `env` is the `env` text of the runner of the repository (see Runner), such as an image digest, so a new environment proves each check again. A result is `pass` or `fail`, with a summary of at most 4096 bytes and an optional log URL of at most 2048 bytes. A pass is final: ward keeps it and never asks for that key again. A fail ends only the land that waited for it. A later land of the same tree asks for the check again. A fail ends a land only if it arrived after that land started to check that tree. When one key has both a pass and a fail, the check is flaky for that tree. ward keeps every result, and the status API of a land shows the flaky checks.

Runner. `WARD_RUNNERS` is a JSON list of `{repo, kids, min_isolation, env}`, one entry for each repository (see Dispatch). An unknown field, a repeated `repo`, an empty `kids`, a `kid` that repeats and an unknown `min_isolation` refuse the start. An entry may carry `"mode":"pull"`, which is the only mode. `env` may be empty. A check request is `{request_id, repo, tree, commit, check, check_hash, env, base, base_tree}`. `check` is the check object of the file. `base` and `base_tree` are optional: `base` is the commit that the change under check starts from, and `base_tree` is its tree. For the first land of a train, `base` is the tip of the target ref. For a later land, it is the trial commit of the land before it. A runner that does not know the fields ignores them. A request that several lands share keeps the values of the first land that opened it. `commit` is a commit of motte whose tree is `tree`, so the runner can check it out. ward stores each request as open and a runner leases it. The lease starts the deadline of the request: a request with no result `timeout_seconds` plus 10 minutes after its latest lease began is replaced by a new request with a new `request_id`, unless a runner holds a live lease on it. A request that no runner has leased has no deadline. ward keeps at most one open request for a key.

The runner answers with `POST /v1/results` and a `check` token of the repository. The body is `{request_id, status, summary, log_url}`. `status` is `pass` or `fail`. A body with an unknown field, another `status`, a `summary` of more than 4096 bytes or a `log_url` of more than 2048 bytes answers 400 `invalid_body`. An unknown `request_id` answers 404 `not_found`. A request of another repository answers 403 `forbidden`. A second result for one request answers 200 and changes nothing. A result wakes the land that waits for it, so no land polls. The check store opens a request for a key in one transaction. It opens none while an open request or a pass exists for the key. A caller may also give a mark, a result ID: the store then opens none while the key has a `fail` with an ID above the mark (a fail at the mark or before it does not count), so a result that arrives between the verdict read of a land and its request does not make a second request. The land service gives the mark of the land.

### Dispatch

Runners pull. A request waits in the store as open (`internal/dispatch/pull`). A runner dials out to ward, so it needs no inbound network and works behind a tunnel or a firewall. A request is `Queued` until a runner leases it, `Leased` while a live lease holds it, and `Done` when a result closes it or `Superseded` when a newer request for its key replaces it. A request with a live lease is never superseded. The store replaces a request only if the time of its last lease acceptance is still the time that the caller read, so a lease that arrives after the decision keeps the request. The entry has `kids`, a list of runner identities, and `min_isolation` (`gvisor` by default, or `container`).

- `POST /v1/runner/leases` with a runner token and the body `{"isolation"}`. ward holds the poll for up to 20 seconds and reads the store again every 500 milliseconds on the injected clock (see Long polls). It answers 200 `{lease_id, ttl_seconds, request}` for the oldest open request of a repository that the `kid` serves at that isolation that has no live lease, or 204. A `kid` that no entry lists, or an `isolation` below the `min_isolation` of every repository that the `kid` serves, answers 403 `forbidden`. A repository with a lower minimum serves a runner that a stronger one refuses; a runner never gets a repository whose minimum it does not meet.
- `POST /v1/runner/leases/{lease_id}/renew` with the runner token of the same `kid`. It sets the end of the lease to now plus `ttl_seconds` (60) and answers 200 `{ttl_seconds}`. A lease that the runner does not hold, a lease that a newer lease replaced, and a request that is closed answer 410 `lease_lost`. A lease of a repository whose `WARD_RUNNERS` entry no longer lists the `kid` also answers 410. A `kid` that no entry lists answers 403 `forbidden`. The runner stops the check then. The runner renews about every third of `ttl_seconds`.
- A lease that is not renewed ends. The same request, with the same `request_id`, is then leasable again: the queue is the open requests of the store, so a restart of ward loses no lease state and no request. Each new lease sets the start of the deadline again, so a request that waits in the queue has no time limit. A request with no result `timeout_seconds` plus 10 minutes after the latest lease began is replaced by a new request with a new `request_id`, unless a runner holds a live lease on it. Then ward looks again when the lease ends, and the request is replaced only if the lease ended and the time is over. A request with a live lease is never replaced, so a runner that works on it does not get `lease_lost`, and the new request does not go to the back of the queue.
- `POST /v1/runner/leases/{lease_id}/grant` with the runner token of the same `kid` and no body. It answers 200 `{grant, exp}`: `grant` is a motte grant of the scope `read` for the repository of the request of the lease, with no `refs`, the subject `ward-runner:<kid>`, and `exp`, its expiry in Unix seconds, `grant.ShortLife` (1 minute) after ward signs it. ward signs it with the key of `WARD_MOTTE_KEY_FILE`, the signer of the land and the mirror. It signs one only while the lease is live: the `kid` holds it, its end has not passed, no newer lease replaced it, the request is open, and an entry of `WARD_RUNNERS` for the repository of the request still lists the `kid`. Otherwise it answers 410 `lease_lost`, and a `kid` that no entry lists answers 403 `forbidden`. A grant that ward signed before a lease ended lives at most 1 minute after it, plus the clock skew that motte allows. The answer has the shape of the grant URL source of motte (`{"grant","exp"}`), so a motte client of the runner can name the route as its grant URL with the runner token as its bearer. The runner holds no motte grant of its own (see Standalone runner).
- The runner posts the result to `POST /v1/results` with a `check` token whose `kid` is its own. ward accepts the result only when the `kid` is in `kids` of the entry and has leased that request; otherwise it answers 403 `forbidden`. A runner whose lease ended may still post: the result is a fact about the tree, and a second result changes nothing.

Identity. Each runner has its own key. ward trusts the public key in `WARD_TRUSTED_KEYS` with the scopes `runner` and `check`. A runner is registered for a repository by its `kid` in the `kids` of the entry. To revoke one runner, remove its key from `WARD_TRUSTED_KEYS` or its `kid` from `kids`: no other runner changes.

Isolation. The default minimum is `gvisor`. A `container` runner serves a repository only when its entry says `"min_isolation":"container"`. Nothing lowers the minimum by default. The runner reports the `Isolation` of its sandbox at each poll. `WARD_RUNNER_SANDBOX=auto` resolves to `gvisor` and fails at start without `runsc`.

### Runner protocol

The package `runnerproto` is the one definition of the runner wire. It exports `Check` with `Hash`, `Request`, `Result`, `Status`, `Decode` for a request, `MintCheckToken` and `PostResult`. `runnerproto/runner.schema.json` is the JSON schema of the bodies. ward, `ward runner` and a runner of another author use this package or this schema. Golden tests fix the exact bytes of the request, of the lease messages and of the result. A change to those bytes is a change to this contract.

The package exports the lease wire: `LeasesPath`, `RenewPath`, `LeaseWait`, `Isolation` (`container`, `gvisor`) with `Rank` and `AtLeast`, `LeaseRequest`, `Lease`, `Renewal`, `MintRunnerToken`, `PollLease`, `RenewLease`, and the grant wire `GrantPath`, `Grant` and `FetchGrant`. The schema and the golden tests cover them (see Dispatch).


### Standalone runner

`ward runner` is a check runner that needs no service except ward and motte. It serves no port. It reads its configuration from the environment:

| Variable | Meaning |
|---|---|
| `WARD_RUNNER_MODE` | Optional. `pull` is the only value. |
| `WARD_RUNNER_WARD_URL` | Base URL of ward. Required. |
| `WARD_RUNNER_KID`, `WARD_RUNNER_KEY_FILE` | `kid` and private key file (a PKCS#8 PEM block of an ML-DSA-65 private key) that sign the check tokens. The `kid` must be in `WARD_TRUSTED_KEYS` of ward with the scopes `check` and `runner`. Required. |
| `WARD_RUNNER_MOTTE_URL` | Base URL of motte. Required. `WARD_RUNNER_MOTTE_GRANT_FILE` is no longer read: a runner that has it set refuses to start. |
| `WARD_RUNNER_SANDBOX` | `gvisor`, `container` or `auto`. Default `auto`, which means `gvisor`, the default minimum isolation of a repository. `auto` and `gvisor` fail the start when `runsc` is missing: `auto` never drops to a weaker sandbox. `container` is the only way to run without `runsc`. |
| `WARD_RUNNER_ENGINE` | Container engine command, such as `docker` or `podman`. Default `docker`. |
| `WARD_RUNNER_IMAGE` | OCI image in which each check runs. Required. |
| `WARD_RUNNER_NETWORK`, `WARD_RUNNER_MEMORY` | Engine network mode (default `none`) and memory limit (default `4g`). |
| `WARD_RUNNER_CONCURRENCY` | Most leases at one time. Default 1. |
| `WARD_RUNNER_WORK_DIR` | Directory of the tree checkouts. Default the temporary directory. |
| `WARD_RUNNER_CACHE_DIR` | Root of the durable caches. Empty means no cache. |

For each lease the runner gets its motte grants from ward (see Dispatch): it asks for a grant when it first needs one, keeps it until 15 seconds before its `exp`, asks again then, and asks up to 3 times with a pause of 1 and 2 seconds when ward does not answer. An answer 4xx other than 429 ends the asks, and once the lease ends the runner drops the grant and asks no more. For each lease the runner makes a directory, reads the commit with motte, refuses it when its tree is not `tree`, and writes the files of that tree with the motte tree and blob routes into a fresh directory. It keeps no clone and no checkout between checks. It refuses an entry name that could leave the directory and an entry of mode 160000. It counts a tree once for each entry that names it, because each entry makes its own directory, and it fails the check run before it writes more than 100000 directories, 1000000 files or 16 GiB of file bytes. The fetch has a deadline of 10 minutes. A fetch that breaks a limit or the deadline posts `fail` with `runner error:` like any other fetch failure. Diff. This is a contract of every runner, and `ward runner` is its reference implementation. Before a runner runs a check, it MUST give the check the diff of its change, or the reason that it has none. The diff is the change from `base_tree` to `tree` of the request, in the unified format of `git diff` with 3 lines of context and the prefixes `a/` and `b/`, with a line `Binary files a/<path> and b/<path> differ` (`/dev/null` in place of the side that does not exist) for a file whose old or new content has a zero byte in its first 8000 bytes, and for a submodule entry. A change between a file, a symbolic link and a submodule is a deletion of the old entry and then an addition of the new one, as in `git diff`. The check reads it at the path in `WARD_DIFF_FILE`, and it MUST NOT be able to change it. With no diff, `WARD_DIFF_FILE` MUST be set to the empty string, also when the image of the check sets it, and `WARD_DIFF_ERROR` MUST say why: `diff too large`, `the request has no base` for a request without `base_tree`, or a text that begins `diff failed:`. A diff MUST NOT fail the check run: the check decides what to do without one. The diff of a later land of a train is against the trial commit of the land before it, its `base`, so each land gets the diff of its own change. A check that reads the diff should have `"key":"change"`, so its result belongs to the base tree and the tree. `ward runner` compares the two trees with the tree route of motte, at most 10000 entries for each request, reads only the blobs of the paths that differ, and writes the diff to a file of mode 0644 outside the checkout, which a container sandbox mounts read-only at `/ward/diff.patch`, and removes it after the run. Its diff is bounded by 16 MiB: each changed entry counts 256 bytes plus twice its path, each changed path counts the sizes of its old and new blobs, and the text counts as it is written, one file at a time, against what is left. The walk visits at most 1000000 entries of the two trees. A diff that passes a bound is `diff too large`. The line diffs of one diff share a budget of 1 minute; when it is spent, a file gets a coarser diff that is still correct (a block of removed lines and a block of added lines). It stops between files when the lease ends. A path with a control character, `"` or `\` would need the quoting of git, which its diff does not do, so such a change gets `diff failed:`. It runs `check.run` with the directory as the working directory in the sandbox, with the limit `timeout_seconds`. It posts `pass` when the exit code is 0. It posts `fail` with the exit code or `timed out`, and the last output, in `summary` (at most 4096 bytes), when the exit code is not 0 or the time passes. It posts `fail` with `runner error:` when the fetch or the sandbox fails. It posts with a check token that lives 10 minutes, repeats a post that fails with a network error, a 5xx or a 429 up to 8 times with a backoff, and stops at another 4xx. The result key is the one of the request: `(repo, tree, check hash, env)` is what ward derives from its own request, so the runner changes nothing about it.

Sandbox. The interface `sandbox.Sandbox` has `Isolation()`, the level at which it isolates (`gvisor` or `container`), and `Run(ctx, Spec) (Outcome, error)`. `Isolation` is a property of the implementation, and the runner reports it at each poll. The runner never runs an argv on the host. The run spec also has an optional `Diff`, a host file that the argv reads at the path in `WARD_DIFF_FILE` (a container implementation mounts it read-only at `/ward/diff.patch`), and `Env`, more variables of the argv. The implementations `container` (any OCI engine with its default runtime) and `gvisor` (the same engine with `--runtime runsc`) run the argv in a container with no network by default, a read-only root file system, a writable `/tmp` and tree directory, no capabilities, `no-new-privileges`, a memory and process limit and the uid of the runner (65532 when the runner is root). A timeout or a cancel removes the container and kills the process group of the engine command, so no process of the run is left. The implementation `fake` runs the argv on the host: it exists for tests only, no configuration selects it, and `cmd/ward` never imports it.

Cache. With `WARD_RUNNER_CACHE_DIR` the runner keeps a directory for each repository and env, named by a hash of each, on local disk across runs. The sandbox mounts it read-write at `/cache` (the container implementations) and sets `WARD_CACHE_DIR`, `GOCACHE` (`$WARD_CACHE_DIR/go-build`), `GOMODCACHE` (`$WARD_CACHE_DIR/go-mod`) and `XDG_CACHE_HOME` (`$WARD_CACHE_DIR/xdg`). A check sees only the cache of its own repository and env, so one repository cannot read or poison the cache of another. Code of a repository can still change the cache of that repository; the `env` still keys each result. The sandbox suite checks that a cache persists for one directory and is invisible to another.

CI runs the sandbox suite on `fake` and, when the job has a container engine, on `container`; the job sets `WARD_REQUIRE_ENGINE`, so the suite fails and does not skip when no engine answers. The `gvisor` suite skips when `runsc` is missing, unless `WARD_REQUIRE_GVISOR` is set.

### Runner host

A runner lives on any Linux host that meets this contract. ward holds no provider code: no cloud SDK, no metadata service call. A provisioning tool of any provider (a module, cloud-init, a hand-built machine) only has to deliver the host:

- Linux with a container engine (`docker` or `podman`).
- `runsc` (gVisor) registered as a runtime of the engine, and `/dev/kvm` usable by the service user for its KVM platform.
- A cache directory and a work directory on local disk, not on a network file system and not on `tmpfs`.
- Outbound HTTPS to ward and to motte. Nothing inbound.
- A user for the service, the `ward` binary and the check key file of the runner. The host holds no motte grant.

`ward runner install` checks on the host that runs it that the container engine and `runsc` are executable and that `/dev/kvm` is usable. It does not check that the engine registered `runsc` as a runtime; the runner finds that when it runs a check, and posts a runner error for the check. It needs `--ward-url`, `--kid`, `--motte-url` and `--image`. It writes `/etc/systemd/system/ward-runner.service` and `/etc/ward-runner/runner.env` for a pull runner, creates the cache and work directories and the check key when absent, and prints the `WARD_TRUSTED_KEYS` entry and the `kids` change to make in ward. It prints each missing prerequisite that it checks and exits 1 when any is missing; the files are written either way. `--root` prefixes every written path. The command reads only the host and is Linux only. The seam table lists `runner-host` as a contract: it has no code interface, so it needs no suite and no second implementation.

### Local check

`ward check [--dir PATH] [--only NAME]` reads `.ward/checks.json` from the working tree at `PATH` (default `.`), with the parser of the service (`check.ParseFile`), and runs the `run` vector of each check in file order at `PATH`. It streams the output of each check, and then prints a line `pass` or `fail` for each check with its time. `--only` runs the one check with that name. It exits 0 when every check passed, 1 when a check failed or timed out, and 2 on a usage error, an unreadable or invalid check file, or an unknown `--only` name. Each check has its `timeout_seconds`.

The command is local and not authoritative. It never contacts a ward server and posts no result. A result counts for a land only when it is keyed by `(repo, tree, check hash, env)` and a runner with a `check` token posts it, so a pass on a workstation does not count for a land.

## Land

A land moves a motte branch onto a ref through the trial land and the land of motte (see Land of motte). The ref is always green: it only ever holds a tree that passed every required check of the tip it replaced.

`POST /v1/lands` takes the JSON `{id, repo, ref, branch, base, delete_branch}`. `repo` and `branch` are required. `base` is the commit that the branch was built on: the merge base of the branch and the ref, which the caller finds with git from its own history, as 40 lower-case hexadecimal digits. A `base` that is not 40 lower-case hexadecimal digits answers 400 `invalid_body`, and a land with a `base` uses it unchanged. A body without `base` comes from a caller that has no local history, such as a `ward land` in a workspace without a git directory: the worker finds the base itself, with the walk of step 2 below, and logs the fact at info level. `base` stays optional. `ward land --base COMMIT` sends `COMMIT` as is. Without `--base`, `ward land` in a git working tree sends the merge base that git finds, and in a directory that is no git working tree, the normal case of a jj workspace, it sends no `base` and prints nothing. `ref` is a stored ref name of motte and defaults to `main`. `id` is optional, 8 to 48 characters of `a-z`, `A-Z`, `0-9`, `_` and `-` that begin with a letter or a digit (the id becomes a land id and part of a ref name of motte), and the caller chooses it so that a retry reuses it. A repeat of an accepted `id` with the same `repo`, `ref`, `branch`, `delete_branch` and, when it sends one, `base` answers 202 with the existing land and makes no second land, and signals the queue of the ref again when the land has not ended; a failed signal answers 500 `internal` and keeps the land, so a retry with the same `id` signals again; ward answers it before it checks the ref list, so a change of the list does not refuse a retry. An `id` that belongs to a land with other values answers 409 `land_id_in_use`. Without an `id`, ward chooses one. A `ref` that no pattern of `WARD_LAND_REFS` names answers 403 `ref_not_allowed`, and ward records no land. Before it records a land that carries a `base`, ward asks motte for a trial land of the change alone on the tip of the ref. When motte refuses the change itself (a range of more than 1000 commits, a merge commit in the range, a range that does not reach `base`, or a change that is too large) the answer is 400 `land_invalid` and ward records no land. A conflict is no refusal, because the ref moves. A failed read or trial refuses nothing: the train decides. `delete_branch` defaults to false. The caller needs a `land` token (see Caller token). The `repo` of the body must equal the `repo` of the token, else 403 `forbidden`. A token of another scope answers 403 `forbidden`. A body with an unknown field answers 400 `invalid_body`. ward records the land in the state store and answers 202 with the land.

`GET /v1/lands/{id}` answers the land. The caller needs a `land` token of its repository, else 403 `forbidden`, and an unknown `id` answers 404 `not_found`. With `?wait=SECONDS`, at most 60, it answers when the state of the land changes or when the wait ends. A `wait` that is not a whole number of 0 to 60 answers 400 `invalid_body`. With `&state=STATE`, where `STATE` is a land state, the state of the land at the time of the request is compared with `STATE`: the answer comes at once when they differ, and else when the state changes or the wait ends. Without `state`, the state at the time of the request is the baseline. Another `state` text answers 400 `invalid_body`. The wait ends by the injected clock, and ward reads the land again every 500 milliseconds on that clock (see Long polls). The land is `{id, repo, ref, branch, state, tree, checks, tip, generation, fast_forward, commits, branch_deleted, error}`. `state` is `queued`, `checking`, `landing`, `landed` or `failed`. `checks` lists each required check with its name and its state: `pending`, `pass`, `fail` or `flaky`. `error` is set when the land failed: `{code, message, details}` with the code `land_conflict` (`details.paths`), `land_invalid`, `check_failed` (`details.check`, `details.summary`, `details.log_url`), `land_stale`, `required_check_missing` (`details.check`), `land_timeout` or `internal_error`.

Queue. One worker for each `(repo, ref)` takes the lands of that ref in the order of acceptance. The queue of a ref is a workflow of the seam `workflow.Driver` (see Durable work) with the key `land:<repo>:<ref>`: each run is one pass over the oldest lands of the ref. The state store holds each land and its state, so a restart resumes every land that has not ended: `Pending` lists each ref that has one, and the pass reads the stored verdicts of the checks again, so the queue needs no signal and no timer after a restart. A land that is checking stores its trial: the head and the base that the trial used, the result of the trial and the required checks. A run that finds a train of such lands reads the check file of each stored trial commit again and applies the rule of step 3 under the current configuration, so a restart with a new `WARD_REQUIRED_CHECKS` and a trial stored by an earlier release are judged too. It then judges and lands the train with no second trial, so a branch that moves while its checks run still lands the head that the checks judged; a land that goes back to the queue drops its trial. A run that waits for a check result ends, and it returns the time one minute later as a backstop against a lost wake, not as the normal path. The check manager calls a function with the repository of a result after it stored the result, and the land service signals the queue of each ref of that repository that has a land that has not ended, so a result that comes while a pass runs makes another pass. The only other timer of the queue is the pause of 2 seconds below. A restart of a land in the state `landing` repeats its stored call of step 6 with the same values. If the state store cannot read or record a land, ward logs the error and the worker of that ref waits and tries again, with a wait that doubles from 1 second to 1 minute and starts again at 1 second after a success. The land stays as it was. The worker takes the oldest lands of the ref that have not ended, at most 8, and judges them as one train.

Train. A train is the ordered list of the oldest lands of one ref. The worker does these steps for it:

1. Read the tip of `ref` with the commit API of motte, and read the check file at that tip with `GET /v1/repos/{repo}/files/{commit}/{path}` of motte (`.ward/checks.json`). ward parses no git tree. A tip with no such file, or where the path names a directory, has no required checks. A read that fails, a missing ref, or a check file that is not valid fails or retries the first land only, and the lands after it are judged when they are first. A repository with required checks and no runner fails the first land with `land_invalid`. When `WARD_REQUIRED_CHECKS` names the repository and the ref and the check file lacks a check of a listed name, the first land fails with `required_check_missing` and `details.check` names the missing check; this applies also to a tip with no check file. A later land of a train is judged against the check file of the trial commit before it in the same way: if it lacks a listed check, the train ends before that land, and the land is judged when it is first.
2. Read the head of each branch. Ask motte for a trial land: `POST /v1/repos/{repo}/lands:trial` with `{tip, changes: [{head, base}]}`, where `base` is the `base` of the land. A land without a base (see above) gets it from the first-parent walk of the tip and the head, one land at a time. Each change lands on the result of the one before. motte writes the new objects, so a runner can fetch them, and moves no ref. The answer has one item for each change: `{base, tree, tip, commits}`, a conflict with its paths, or an error. A first change that conflicts ends its land with `land_conflict`. A first change that motte refuses ends it with `land_invalid`. A later change that conflicts or is refused ends the train before it, because it may conflict only with an earlier change: it stays queued and is judged when it is first. A missing branch after the first ends the train before it in the same way.
3. Check. Before it asks for any check, ward reads the check file of the trial commit of each land, the file that the land would leave on the ref. When that file exists and does not parse or breaks a rule, the first land fails with `land_invalid` and a message that begins `the check file of the change:`. When it lacks a check that `WARD_REQUIRED_CHECKS` lists for the ref (a deleted file lacks every listed check), the first land fails with `required_check_missing` and `details.check` names the check. A later land whose file breaks either rule ends the train before it, and is judged when it is first. A read of that file that fails ends or retries the first land like a failed read of the tip. A land whose file is valid passes on to the checks. ward sets each land of the train to `checking` on the tree of its item. The checks of the first land are the ones of the check file at the tip. The checks of each later land are the ones of the check file of the trial commit of the land before it, because a land that changes the file changes the rules of the lands after it. A later land whose file cannot be read, or whose checks need a runner that the repository lacks, ends the train before it, and is judged when it is first, against the real tip. For each tree, it sends a request for each required check that has no pass, with the `tip` of the item as the commit that the runner fetches, and waits for the results. The state of each check shows on its land. The first land whose tree has a fail ends with `check_failed` once every land before it has passed, and the lands after it go back to `queued`. The lands before it are the passing prefix. A pass for a tree is reused, as for any tree. A land that was checking the same tree before a restart keeps its mark, so a fail that was recorded before the restart still ends it.
4. Land. For each land of the passing prefix, in order, ward calls `POST /v1/repos/{repo}/lands` of motte with `{id, ref, base, head, expect_tree}`, where `base` is the base of the land, `head` is the head that the trial used, `expect_tree` is the tree of its item, and `id` is `<land id>-<attempt>`. `attempt` counts the times that the land reached this step, from 1. So no single land of motte holds the commits of the whole train, and the limit of 1000 commits of motte applies to one land. ward stores `attempt`, `base`, `head` and `expect_tree` before the call, so a repeat after a crash carries the same `id` and values, and motte answers it with the first result. The call carries a `merge` grant that ward signs with its own key (see Service). The grant lives 1 minute, has the subject `ward`, and names the target `ref` in `refs`, so it moves no other ref. The trial land carries the same grant, and the delete of step 5 carries a `merge` grant that names only `branch`. A `merge` grant lands on a protected ref, so a protected `main` is landable. A success ends the land as `landed` with the answer of motte, and the next land of the prefix goes on the tip that it made, so it lands the tree of its trial. An answer 409 `vcs_land_stale` means that another writer moved the ref, and a conflict means that a change that another writer made clashes with it. The land in question goes back to the queue, and the lands after it in the prefix go back to `queued`: the train runs again from the new tip. A land goes back at most 8 times, and then fails with `land_stale`. A land call has no definite answer when it ends with `vcs_land_timeout`, a passed time limit, a failure of transport (a reset connection, an end of the stream, a failed dial), or a 5xx answer. ward repeats such a call with the same `id` and values, after a pause of 2 seconds, because motte may have done it, and motte answers the repeat with the first result. These repeats do not count against the 8 times, and they end only with an answer of motte, so a call that never gets an answer holds the queue of the ref. A local fault of ward and any other 4xx answer are not in this class: they end the land with `internal_error`, except the answers named below. A failed read or trial is tried again from step 1 and counts against the same 8 times, and then the land fails with `land_timeout`. A read has a limit of 10 seconds, because a replica of motte can need several seconds for its first reads. The land call has the limit of the client, 35 seconds. An answer `vcs_land_conflict` fails the land with `land_conflict`. The answers `vcs_land_invalid`, `vcs_not_found` and `vcs_object_too_large` fail it with `land_invalid`. Any other failure of motte fails it with `internal_error`.
5. Clean up. If `delete_branch` is true and the land succeeded, ward deletes the stored ref `branch` with the generation that it read in step 2, so a branch that a caller pushed again after that read stays (the delete is a compare and swap on the generation). ward does not delete `branch` when it equals `ref`, when a pattern of `WARD_LAND_REFS` names it, or when a protected ref pattern of motte names it, so it never deletes a ref that a land may target or a protected ref. A `merge` grant writes a protected ref, so ward first reads the patterns with `GET /v1/repos/{repo}/protected-refs` under an `operator` grant of its own key, the grant that it already signs for the events of motte; when that read fails, the branch stays. The delete carries the `merge` grant that names only `branch`, so that grant is not wider. A delete that fails does not fail the land: the land ends `landed` with `branch_deleted` false, and ward logs a warning with the land ID, the branch and the error.

A train never lands a tree that no check judged, and each land reports its own result. A train of one land is a land.

`ward land [--ref REF] [--delete-branch=false] [-C DIR] [--remote NAME] REPO BRANCH` sends `delete_branch` true unless `--delete-branch=false` is set, so a landed branch does not stay as a ref. It finds the base with `git merge-base` in the working tree `DIR` (default the current directory), between `BRANCH` (the local branch, else the remote-tracking branch of `NAME`, default `origin`) and the remote-tracking ref of `REF` of that remote, so the caller fetches first; a tree that lacks either exits 2. It posts the land with that base and then reads it with `wait=60` until it ends. It sends `wait=60` and `state=` with the last state that it saw. It reads `WARD_URL`, and a token from `WARD_TOKEN`, or else it signs a `land` token for `REPO` that lives 1 hour, with the ML-DSA-65 key file `WARD_KEY_FILE` and the `kid` `WARD_KID`. The key file is a PKCS#8 PEM block of an ML-DSA-65 key; any other key exits 2. Else it uses the token that `ward login` saved (see Human identity). With none of these it exits 2. It sends the token as `Authorization: Bearer`. It prints `checking <name>` once for each required check that has no pass when the state is first `checking`. On success it prints the lines `landed ...`, `tip <commit>`, `generation <n>`, `fast-forward` when it applies, one `<old> -> <new>` for each commit, and `branch deleted` when it applies, and it exits 0. On a failed land it prints the code and the message to standard error, the paths of a conflict, and the check, summary and log URL of `check_failed`, and exits 1. A request that fails before the server accepts the land is not sent again, because each `POST /v1/lands` makes a new land. After the server accepts the land, a read that fails with a transport error or a 5xx answer is tried again for the same land ID, with a pause that grows from 0.5 s to 10 s. The retries stop when 2 minutes pass after the first failure without a good answer, and a read ends at that time. The command then prints that it lost contact, the land ID and the route to read, and exits 1. The land goes on in the server, so its state is the truth. A read that fails with a 4xx answer ends the command at once. Any other failure exits 1. A usage error or a missing credential exits 2.

Contract tests land through a real motte and a fake runner that the test drives. They check: a land onto a ref without a check file; a land that waits for a pass and then lands the exact tree; a fail that ends the land and moves nothing; the reuse of a pass by a later land of the same tree; a fail that a later land of the same tree asks for again; a flaky check; a check file that a branch changes, which does not judge that branch; a branch that leaves a check file that does not parse, breaks a rule or drops a required check, which is refused before any check and moves nothing; a ref that another writer moves during the checks, which makes the land check the new candidate; lands that queue behind a check, which land as one train with one motte land and one result for each caller; a failing change in such a train, which fails alone while the changes before it land and the changes after it are judged again; a change that is too large for one land, which is refused at enqueue; a conflict with its paths and an unmoved ref; a restart that resumes a land; the refusal of a token without the `land` or `check` scope or for another repository; `delete_branch`; and the exit codes of the command.

## Release

The image `ghcr.io/majorcontext/ward` is built from `images/ward/Dockerfile`: a static binary (`CGO_ENABLED=0`) on a `debian:bookworm-slim` base that is pinned by digest, with `git` and CA certificates, and it runs as the non-root user 65532. The mirror runs the `git` binary, and a distroless static base has none. The workflow `.github/workflows/image.yml` builds and pushes it for `linux/amd64` and `linux/arm64` on a tag `v*`, with the tag as the version in the binary.

The workflow `.github/workflows/release.yml` publishes the binary on a tag `v*`. It runs `go run ./internal/release/cmd/release build -version TAG -out dist`, which cross-compiles `./cmd/ward` with `CGO_ENABLED=0 GOOS=linux -trimpath` for `amd64` and `arm64`, with `-X main.version=TAG`, so `ward version` prints the tag. The command writes `ward-linux-amd64`, `ward-linux-arm64` and `SHA256SUMS`, which lists the sha256 digest of each binary in the format of `sha256sum -c`. Then `release publish -dir dist -tag TAG` sends the files through the seam `publish.Publisher`; the default destination `github` creates the GitHub release of the tag when it is absent and uploads the three files to it, replacing files of the same names. A box that needs `ward` downloads the asset of its architecture and checks it against `SHA256SUMS`, and compiles nothing. A tag publishes the image, the chart check and the binary as three separate workflows.

The chart `charts/ward` runs one replica with the strategy `Recreate`, because the SQLite state store has a single writer. A PersistentVolumeClaim holds `WARD_DATA_DIR`. The chart mounts the motte signing key, the hook secret and the credential of each mirror (a token file, or a GitHub App key) as files from Kubernetes Secrets. `WARD_MIRRORS` comes from the values. Liveness uses `/health` and readiness uses `/ready`. The CI job `chart` lints the chart and renders it with each file of `charts/ward/ci/`.

## Durable work

Durable state is in the state store. Durable work is a workflow: a resumable step over that state, driven through the seam `workflow.Driver` of `internal/workflow`. The land queue, the mirror, the check manager and the prune of old state use the seam (see Land, Check workflows, Mirror workflows and Prune workflow). A long poll holds no workflow (see Long polls).

A workflow has a `Key` and a `Step`: `func(ctx, key) (Next, error)`. Each workflow kind has its own driver, and a key names its kind and its subject, for example `land:<repo>:<ref>` or `mirror:<repo>`, so that keys of two kinds never meet. A step reads the durable state of the key, does the work that it can do now, records the result in the state store, and returns. `Next.At` is the time at which the key needs a run again. A zero `Next.At` means that the key needs a run only after a signal. A step keeps no state outside the state store. A step writes the records of one decision in one store transaction (`SaveLands`), so a stop leaves the state before the decision or after it. A `SaveLands` call holds the lands of one queue key, so a transaction never spans two keys, and the store refuses a call with lands of two keys. The queue key of a land never changes, so the store refuses a save that names another repository or ref than the stored land. A check result and a replacement request keep the key of their request (repository, tree, check hash, environment and base tree), so `AddResult` and `Supersede` refuse a result or a replacement with another key. The one write that is not in the transaction is a move of a ref in motte. It is safe because the tree that it moves the ref to was judged, and a replay of the stored call, or a new pass from the ref, re-derives the state. A step that has a wait of its own, such as a backoff, returns it as `Next.At`.

The driver has two methods. `Start(ctx)` calls `Pending`, a function of the workflow that lists every key that has work, and runs each of them once, so a restart resumes the work. A driver starts once. `Signal(ctx, key)` records that the state of the key changed. It returns an error when the driver cannot record that.

A workflow does not build its driver. Its constructor takes a `workflow.Factory`, a function from `workflow.Bound` (the `Step`, the `Pending`, the clock and the log of the workflow) to a `workflow.Handle`, which is a `Driver` with a `Wait` that returns when every run has stopped. `cmd/ward` is the composition code: it passes `local.Factory`, so only that code names a driver implementation.

A step writes only the records of its own key. It submits work to another key through an ingress operation, which is a call of the state store with these properties:

- It records a request for the owner of the target key and nothing else. It writes only the fields that name the request and make it due, and never a field that the step of the owner writes as its result. `Triggers` of the mirror store writes `dirty`, `version`, `dirty_since`, `next_attempt`, `last_partition` and `last_seq` of a ref record, and never `pushed`, `attempts` or `failure`. `OpenRequest` of the check store writes one open request for a key, and never a result, a verdict or a lease.
- A repeat of a submission is safe: it leaves the request in place and can only cause one more run of the owner, whose own writes are idempotent. `Triggers` also raises `version` on a repeat, so a push that is in flight leaves the ref dirty.
- It does not wait for the owner and reads no state of the owner that it must act on.
- The submitter signals the target key after it. A failed `Signal` loses no request, because the request is in the store and `Pending` lists it at the next start. The land service and the check manager return the error of `Signal` to their caller, and a repeat of their ingress then signals again. The mirror logs the error of `Signal` and relies on `Pending`.

The ingress operations are `Triggers` and `OpenRequest`. A write that does not meet these properties is not an ingress, and a step does not make it.

Each record has one owner, the key whose step writes it. A land belongs to `land:<repo>:<ref>`. A check request, its results and its leases belong to `check:<repo>`. A ref record and a Want of a mirror belong to `mirror:<repo>`, and the service record belongs to the service key. A few store operations are called from outside the step of the owner, or touch the records of many keys. In the one state store of ward, each of them works as follows:

- `OpenRequests`, `UnfinishedKeys` and the `Pending` lists read many keys and write nothing. `Pending` finds the keys that have work at the start of a driver. During a run, a step may read a stale list, and the write that follows compares what the step read in its own transaction: `Manager.run` reads `OpenRequests`, and `Supersede` compares the state and `AcceptedAt` of the request.
- `MaxResultID` gives the mark of a land. The land step reads it in its own run and stores it on the land in the same `SaveLands`, so that an older mark does not count a failure that came before the land started checking.
- The result route calls `AddResult`. It stores the result under the key of its request, closes the request, and, for a pass, closes the other open requests of the same result key (repository, tree, check hash, environment and base tree). It writes no lease.
- `Lease` writes the lease and `AcceptedAt` of the oldest free request of the repositories of a runner, and `RenewLease` writes only the end of a lease. The pull route sends no signal, so the owner finds the lease at its next run.
- `Prune` belongs to the key `prune:state`. It deletes a land that ended, a request that closed and a lease that belongs to no open request, each before a given time. The mirror steps delete their own records as owners (`ClearWant` and the seed cleanup). `Manager.Post` reads the request and checks the lease before it calls `AddResult`, and `AddResult` does not require that the request still exists. A prune between the two calls leaves a result with no request, and the route answers success.

A store that gives each key its own owner is Planned. It needs three things that the state store does not give, and a change that moves it into the contract states them:

- One owner for the order of `Result.ID` and for the mark that `MaxResultID` reads, or a mark for each repository.
- An `AddResult` that checks that the request exists in the transaction of the insert.
- A `Pending` that lists every key that has work when an owner takes over, and a `Prune` that runs in the serialization of the owner of each record and checks the state and the age again.

Properties that every driver keeps:

- At most one run of a key at a time. Runs of different keys may overlap. A driver that shares keys across instances must end a run that lost its right to run before another instance starts one, and the store writes of that run must not apply after that.
- A run that starts after `Signal` returned sees the state that the signaller wrote before it. A `Signal` during a run of the key makes at least one more run after that run ends. A driver may run a key more often than it is signalled, never at the same time as another run of it, and never loses a signal. So a step is idempotent over the durable state.
- A key with a `Next.At` runs again at that time, or earlier on a signal.
- A step that returns an error is run again after a backoff wait. A signal ends that wait.
- When `ctx` of `Start` ends, no run starts, and the `ctx` of a running step ends. `Signal` after that returns `ErrStopped`, and before `Start` has read the pending keys it returns `ErrNotStarted`, so no run exists until `Pending` has succeeded.

A driver that shares keys across instances also runs the suite `workflowtest.RunShared`. It holds the old run for one minute of test time, and in that time it checks that the new run of a key does not start, even when the old run ignores its context, and that a write of the old run, which completes after the new run started, does not apply. A driver may wait for the old run inside the move or queue the new run behind it, and then the old write comes first and is not stale. Two things are outside what the suite checks: a driver that starts the new run later than that hold, and a store that hides an overwrite inside one `Write` call, because the suite reads the value when the old `Write` returns. The reference in the tests of `workflowtest` shows a draining, a queuing and an overlapping driver, with a fenced and an unfenced store.

The implementations are `local` (goroutines; its `Wait` returns when every run has stopped) and `manual` (a step runs only inside `Settle` and `Advance`, on a clock that the test owns). The suite `workflowtest.Run` checks one driver. It gets the cases for several drivers over shared state with the first driver that shares state.

The seam is shaped for a Durable Object driver: each key is one object, `Signal` is a request to it, `Next.At` is its alarm, and one run is one request or one alarm. So a step returns inside one call, waits on no wall clock, and starts no goroutine that outlives its call. The packages on the step path compile for `GOOS=js GOARCH=wasm` and use no `os/exec`; the check `static` builds `internal/workflow`, `local`, `manual`, `internal/land`, `internal/mirror`, `fakesyncer`, `internal/check` and `internal/prune` for that target, and fails when any of them depends on `os/exec`. Work that needs a git process or the clone cache, such as the git push of the mirror, runs outside the step path.

### Start and stop

`cmd/ward` is an ordered list of components: the trace exporter, the state store, the mirror, the prune workflow, the check manager, the land service and the HTTP server. The mirror is in the list only when a mirror is configured. ward starts them in that order and gives each its own context. A component registers its stop before the next one starts. If a start step fails, or the signal context ends during start, ward stops the components that started, in the reverse order, and returns without an error for the signal. A start step that fails because of the store ends ward with an error. A start step of the mirror that fails because motte or the network failed is not a failure of the start: the mirror retries it, as Failure and backoff describes.

The context of a component ends when its stop begins, so a component keeps working while the components after it in the list drain. A driver whose `Start` returns an error has already joined every run that it launched. When the signal context ends after start, the HTTP server stops first: its request contexts end, a runner long poll that is open answers 204, `Shutdown` waits for the handlers up to 10 seconds and then closes the connections, and ward waits for every handler before the next stop. The land service, the check manager, the prune workflow and the mirror follow. The state store closes after them and refuses a new operation with `ErrClosed` while it waits for the operations that run. The trace exporter stops last.

### Check workflows

The key `check:<repo>` replaces the late requests of one repository. A request that a land or another caller opens stores one open request in one transaction, and then signals the key. A run reads the open requests of the repository again and keeps no state. A request that no runner leased has no deadline. A request that a runner leased is late `timeout_seconds` plus 10 minutes after its latest lease began. A run replaces a late request with one new request (the store does it in one transaction, and it refuses while a lease is live). When a lease is live, the run looks again when it ends, and at least 1 second later. A lease is a write of the store that sends no signal, so a run that sees an open request with no lease returns the time one minute later as a backstop, and then reads the lease and the deadline. A run returns the earliest of these times, and no time when the repository has no open request. A result that a runner posts only stores the result and calls the land service, so a deadline that passed for a closed request makes an empty run. A run that fails to read or write the store returns the error, and the driver repeats it after its backoff of 1 second doubled up to 1 minute; the earlier cap of 5 minutes is gone. A restart lists each repository that has an open request as a key (`Pending`), so a late request is replaced after a restart.

### Long polls

A long poll is a request that waits for a state of the store to change: the read of a land with `wait` and the lease poll of a runner. It keeps no state in the process. It reads the store again every 500 milliseconds on the injected clock, until the state differs or the wait ends or the context ends, so a process that did not make the change sees it by the read. The answer of a route does not depend on which process runs the step. A poll can miss a state that holds for less than the bound, and the answer comes at most one bound after a change. The cost is one read at each bound for each waiter. A long poll starts no goroutine and arms one timer at a time. It is not a step, so it is not a workflow.

### Prune workflow

The key `prune:state` deletes the state that ended more than 30 days ago: the lands that ended, the check requests that closed, and the leases that no request needs. A run prunes at once and returns `Next.At` one hour later. A failed run returns the error, so the driver repeats it after its backoff. The workflow runs on the wall clock, not on the injected clock, so the clock of a test does not count its hour as a timer.

### Mirror workflows

The mirror has two kinds of key. The key `mirror:<repo>` is one run for all mirrors of a repository text, so the clone that they share has one user at a time. The key `mirror-service` runs the start, the Reset and the catch-up. A start sets the Want `init` before the driver starts, and every key of a repository waits until the service has finished it.

A run of a repository takes each mirror in configuration order: the seed if it is wanted, then the Reconcile if a Want `reconcile` is open, the mirror has no record, or its `reset_epoch` is older than the service epoch, then the dirty refs that are due. The run records each result at once and returns `Next.At` as the earliest of the stored `next_attempt` of the refs and the stored `next_at` of the Wants of the mirror. It returns the current time after it did work and one minute later when it waits only for a signal. A failed seed, Reconcile or control step stores `attempts` and `next_at` with the backoff of Failure and backoff, so a signal does not shorten it. A trigger, a gap, a Reset or a request of an operator stores its record and signals the key. The Want `catchup` is set by a gap in the transaction of the hook, and by a start.

## Provider seams

Every external provider sits behind an interface that its consumer owns. A provider is a database, an object store, a forge, a cloud API or a remote credential source. A seam has a conformance suite that every implementation runs, and at least two implementations: a local or in-memory implementation counts. The table lists each seam. The package `seams` of `majorcontext/tools`, run by `internal/seamcheck`, checks the table against the code in CI.

| Seam | Interface | Suite | Implementations | Gap |
|---|---|---|---|---|
| identity | `internal/identity.Authenticator` | `internal/identity/identitytest.Run` | `internal/identity/bearer`, `internal/identity/oidc`, `internal/identity/usertoken` | |
| user-token-store | `internal/identity/usertoken.Store` | `internal/usertokentest.Run` | `internal/state/sqlite`, `internal/usertokentest` | |
| check-store | `internal/check.Store` | `internal/check/checktest.Run` | `internal/state/sqlite`, `internal/state/memory` | |
| land-store | `internal/land.Store` | `internal/land/landtest.Run` | `internal/state/sqlite`, `internal/state/memory` | |
| runner-sandbox | `internal/runner/sandbox.Sandbox` | `internal/runner/sandbox/sandboxtest.Run` | `internal/runner/sandbox/container`, `internal/runner/sandbox/gvisor`, `internal/runner/sandbox/fake` | |
| runner-host | none — a contract of the machine | none — no code interface | none | Contract: a Linux host with a container engine, `runsc` and `/dev/kvm`, local disk, and outbound HTTPS to ward (see Runner host). |
| mirror-store | `internal/mirror.Store` | `internal/mirror/mirrortest.Run` | `internal/state/sqlite`, `internal/state/memory` | |
| mirror-syncer | `internal/syncer.Syncer` | `internal/syncer/syncertest.Run` | `internal/syncer/fakesyncer`, `internal/syncer/gitsyncer` | |
| mirror-remote | `internal/gitremote.Remote` | `internal/gitremote/remotetest.Run` | `internal/gitremote/gitbin`, `internal/gitremote/fakeremote` | |
| mirror-remote-credential | `internal/gitcred.Credential` | `internal/gitcred/credtest.Run` | `internal/gitcred/passwordfile`, `internal/gitcred/forgeapp` | |
| prune-store | `internal/prune.Store` | `internal/prune/prunetest.Run` | `internal/state/sqlite`, `internal/state/memory` | |
| workflow-driver | `internal/workflow.Handle` | `internal/workflow/workflowtest.Run` | `internal/workflow/local`, `internal/workflow/manual` | |
| release-publisher | `internal/release/publish.Publisher` | `internal/release/publish/publishtest.Run` | `internal/release/publish/dir`, `internal/release/publish/github` | |

The suite of check-store also covers `LeaseRepo`, the lease test of a runner grant (see Dispatch). The suite of runner-sandbox also covers the diff file and the variables of a run (see Standalone runner, Diff) in every implementation, and that an isolated implementation keeps the diff read-only.

- A cell that names Go code is `dir.Identifier`: the directory is relative to the module root.
- A row whose Gap cell starts with `Contract:` documents a contract of the machine with no code interface. It is not a gap, so it is not in `testdata/seam-gaps.txt`, and it needs no suite and no implementation.
- A seam that meets the rule has an interface, a suite and at least two implementations. A seam that does not has a reason in the Gap column, and its name is a line of `testdata/seam-gaps.txt`. The list only shrinks: CI fails a gap that the merge base does not list.
- A package under the directory of the interface (the suite excepted), or a package that holds `var _ pkg.Interface = ...`, is an implementation. The table must list it.
- Each implementation has a test that calls the suite function.
- Only an implementation package, a package under `cmd/`, or a package in `testdata/provider-sdk-importers.txt` imports a provider SDK. The SDK prefixes are in `seams/providers.go` of `majorcontext/tools`.
- A provider host name (`ghcr.io`, `github.com`, `api.github.com`, `googleapis.com`, `amazonaws.com`, `r2.cloudflarestorage.com`) appears only in a Go string literal or a YAML file of `.github` or `charts` that `testdata/provider-hosts.txt` lists. The module path and import paths are not literals for this rule.
- A change to a seam updates the table in the same diff.

The suite `identitytest.Run` has an optional Revoked case for a credential that can be revoked. The header, the claim and the key set address of an issuer are configuration, and a vendor host name appears only in documents.

## Planned work

Nothing in this section is built. Each paragraph names the intent and the motte mechanism that it uses.

### Change requests

A change is a stable change ID plus its current commit. An agent rewrites a change many times, so ward records each rewrite as a revision of the same change and keeps the history of revisions. The change ID comes from the `change-id` header that a commit carries and that a land keeps (see Land of motte). A change request is the proposal to land a change on a target ref. It uses motte refs and ref events: a change moves when its ref moves.

### Review threads and approvals

A review thread is a comment on a path and a line of a revision, with replies and a resolved flag. An approval names a revision and a reviewer. ward carries a thread to the next revision when the lines are unchanged. Approvals are policy of ward and use no motte mechanism.

### Merge queue

The queue orders approved change requests for a target ref. It builds on the queue of Land, which already judges and lands trains of lands (see Land, Train). The merge queue adds the order and the approval policy. It lands through `POST /v1/repos/{repo}/lands` with a `merge` grant (see Land of motte). The target ref is a protected ref of motte, so only a `merge` grant moves it (see Protected refs of motte).

### CI orchestration

Checks (see Checks) are flat: each runs alone, and the runner runs them. A pipeline adds jobs with dependencies and artifacts that pass between them. It extends the check file and keeps the result key, so a job whose inputs did not change reuses its pass.

### Vanity Go import host

ward answers the `go-import` meta tag for a configured domain, so `go get` for a vanity import path resolves to the git smart HTTP URL of a motte repository (see Git smart HTTP of motte). The host serves the meta tag only, and the `go` tool fetches the code from motte with a credential that the caller supplies.

## Versioning

The path prefix `/v1` is additive. New fields and new routes are allowed, and clients ignore unknown fields. A breaking change gets `/v2`, served beside `/v1`. The module is tagged with semantic versions.
