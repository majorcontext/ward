# AGENTS.md

Rules for AI coding agents in this repository.

## Read first

Read `docs/architecture.md` before you change behavior. It is the contract. A difference from it is a defect. A spec change updates the spec in the same pull request. A section marked Planned is intent, not contract: build it only after a change moves it into the contract.

## Public repository

This repository is public. No file, commit message, branch name, pull request title or body, or comment may name an internal project, host, address, bucket, person or product of a caller. Name motte, which is public. Use "a control plane" or "a compute service" for any other caller or dependency.

The CI job `leak` runs `leaklint` of `go.majorcontext.com/tools` against the secret `LEAK_DENYLIST`. The job fails when the secret is unset. Never commit denylist content.

## Tests

- Write the failing contract test first for a change in what a caller receives.
- Write a unit test only for pure code: codecs, the token, ref pattern matching.
- Name the failure a test catches before you write it.
- No wall-clock waits in tests: `time.Sleep` and `time.After` only inside a `synctest.Test` bubble; otherwise use channels. A wait that no bubble can hold, such as a cross-process wait, carries a `//lint:allow wallclock REASON` comment on its line. The analyzer `wallclock` of `go.majorcontext.com/tools` enforces this.
- Every top-level `TestXxx` calls `t.Parallel()`, or `testdata/serial-tests.txt` lists it as `package TestName reason`. The analyzer `paralleltests` enforces this.
- Run Go tests with `-race`.
- A test is at most 10 s and a package at most 10 s, unless `testdata/test-time-budget.txt` says more. Make a slow test fast; raise a budget only with a stated reason in the same change. `testtime` of `go.majorcontext.com/tools` enforces the budget in CI only, in its reference environment, where each package runs alone (`go test -p 1`) and a package time is its own cost. It runs with `-time-allowance 3`, so a time that depends on the load of the host passes and a test that hangs fails: only a time above three times its limit fails, where the limit is the budget, made longer for a host that is slower than the reference. A count over its limit fails at any allowance. The land check `test` runs every test with `-race` and checks correctness, not time. It first compiles every package and test in parallel with `go list -export`, because `-p 1` also compiles and reads the build cache one package at a time, and it runs the tests with `-vet=off`, because `static` runs the full `go vet`.

## Provider seams

- Put each external provider behind an interface that the consumer owns. See `docs/architecture.md` "Provider seams".
- Give each seam a conformance suite that every implementation runs, and at least two implementations. A local or in-memory implementation counts.
- Import a provider SDK only in an implementation package or under `cmd/`.
- Name a provider host only in a file of `testdata/provider-hosts.txt`. A non-Go file under `deploy/` may name one without a listing; a Go file under `deploy/` follows this rule.
- Update the seams table in the same diff as a change to a seam.
- A seam that does not meet the rule is a gap row in the table and a line of `testdata/seam-gaps.txt`. The list only shrinks.
- The package `seams` of `go.majorcontext.com/tools` enforces these rules in `go test`, through `internal/seamcheck`.

## Comments

Write no comment by default. A comment states why: a constraint, a hazard, or a rejected alternative. It never restates the code. It carries no history, no date, no person, no pull request number and no path to justify the code.

## Style

- Fix proven problems with the simplest code that works. Add an option or a mechanism only when a caller needs it today.
- Use standard Go style. Run `gofmt` and `go vet`.
- Use ASD-STE100 Simplified Technical English for prose. Use one term for one concept and the active voice.
- Write tooling in Go.

## Commits and pull requests

- Use Conventional Commit subjects: `type(scope): description`, lowercase, no final period.
- Squash merge.
- A commit body gives the problem, the design, the semantic change and the verification. Hard-wrap it at 76 columns.
- Do not hard-wrap a pull request body.
- Add no attribution footer.

## Checks

```bash
go build ./...
go vet ./...
go tool lint ./...
go list -race -test -deps -export ./... >/dev/null
go test -race -vet=off -count=1 -p 1 -json ./... | go tool testtime -time-allowance 3
test -z "$(gofmt -l .)"
GOOS=js GOARCH=wasm go build ./internal/workflow ./internal/workflow/local ./internal/workflow/manual ./internal/land ./internal/mirror ./internal/syncer/fakesyncer ./internal/check ./internal/prune
test -z "$(go list -deps ./internal/workflow ./internal/workflow/local ./internal/workflow/manual ./internal/land ./internal/mirror ./internal/syncer/fakesyncer ./internal/check ./internal/prune | grep -x os/exec)"
LEAK_DENYLIST="$(cat denylist.txt)" go tool leaklint
tofu -chdir=deploy/gcp/tofu init -backend=false -lockfile=readonly && tofu -chdir=deploy/gcp/tofu validate && tofu -chdir=deploy/gcp/tofu test
dir=$(mktemp -d) && cp -r deploy/gcp/tofu/. "$dir" && rm -rf "$dir/.terraform" && cp deploy/gcp/terraform/lock.hcl "$dir/.terraform.lock.hcl" && terraform -chdir="$dir" init -backend=false -lockfile=readonly -input=false && terraform -chdir="$dir" validate && terraform -chdir="$dir" test
shellcheck -x -P deploy/gcp/tofu/files/server deploy/gcp/tofu/files/*/*.sh deploy/gcp/tests/*.sh
```

`ward check` runs the checks of `.ward/checks.json` locally. The `chart`, `leak` and `tofu` jobs stay on GitHub, and so does the workflow `gcp`, which boots the runner of `deploy/gcp` in a VM. They need a network, which a ward check has not. The tests of the module use a mock provider and no account.
