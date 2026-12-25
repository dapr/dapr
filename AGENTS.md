# AGENTS.md

Instructions for coding agents working in this repository. [CONTRIBUTING.md](CONTRIBUTING.md) is the guide for human contributors, and its rules apply to changes made with an agent too.

## Overview

This is `github.com/dapr/dapr`, the Go implementation of the [Dapr](https://dapr.io) runtime: the `daprd` sidecar and the control plane services. Much of the behaviour lives in other repositories, so check that a change belongs here first:

- [dapr/components-contrib](https://github.com/dapr/components-contrib): component implementations (state stores, pub/sub brokers, bindings and so on).
- [dapr/kit](https://github.com/dapr/kit): shared utilities such as logging, errors and retries.
- [dapr/durabletask-go](https://github.com/dapr/durabletask-go): the workflow engine.
- [dapr/docs](https://github.com/dapr/docs): user documentation.

To test against a local copy of the first three, uncomment the `replace` lines in `go.mod`. Never commit them uncommented; CI rejects it.

## Layout

```
cmd/                  Entry points: daprd, injector, operator, placement, scheduler, sentry
  daprd/components/   Registration of the components built into daprd
pkg/                  Library packages
  actors/             Actor runtime
  api/                HTTP and gRPC APIs; logic shared by both is in api/universal
  apis/               Kubernetes custom resource types
  components/         Component registries and loaders
  config/             Configuration, including preview feature flags
  messaging/          Service invocation
  proto/              Generated protobuf code, do not edit
  resiliency/         Retry, timeout and circuit breaker policies
  runtime/            daprd startup and building block processing
  security/           mTLS and SPIFFE identity
dapr/proto/           Protobuf definitions
charts/               Helm charts and CRDs
tests/                Integration, E2E and performance tests, and their guides in tests/docs
docs/development/     Developer guides
```

## Build

```sh
make build                                        # all binaries, into dist/
go build -tags=allcomponents -v ./cmd/daprd       # one binary, faster while iterating
```

The `allcomponents` tag includes every component and is the default. `stablecomponents` includes only stable ones. See [developing-dapr.md](docs/development/developing-dapr.md) for running and debugging a local build, and [setup-dapr-development-env.md](docs/development/setup-dapr-development-env.md) for setting up a machine. A dev container is available in `.devcontainer/`.

## Tests

Every code change needs tests. Choose the type by what the change affects:

| Type | Use it for | Location |
|---|---|---|
| Unit | Logic that can be tested within a package | Next to the code |
| Integration | Behaviour of a running Dapr process: APIs, configuration, startup and shutdown, or how daprd, the app and the control plane interact | `tests/integration/` |
| E2E | Behaviour that needs a real Kubernetes cluster | `tests/e2e/` |

- Many changes need both unit and integration tests. Prefer an integration test over E2E when either would do.
- A bug fix needs a regression test that fails without the fix and passes with it. Run it both ways.
- Before pushing, run the full test packages the change affects, not only the new tests.
- If you couldn't run a test, say so in the pull request.

### Unit tests

```sh
make test                                                     # everything; needs gotestsum
go test -tags=unit,allcomponents ./pkg/actors/...             # one package tree
go test -tags=unit,allcomponents -run TestFoo ./pkg/actors/...
```

Always pass the tags. A few test files only build with `unit`, and are silently left out without it.

### Integration tests

Read [writing-integration-test.md](tests/docs/writing-integration-test.md) before running or adding one.

```sh
go test -race -tags integration ./tests/integration -focus sentry
```

- Select tests with `-focus`, not `-run`. It is a regular expression, case-sensitive by default, matched against the directory under `suite/` plus the struct name, for example `ports/daprd`.
- A focus that matches nothing still passes. Check that the tests you meant to run did run, for example by adding `-v` to a narrow focus.
- Failures name a log file with the output of each process. Read it before changing the test.
- Run one suite at a time on a machine, including across worktrees. Suites share the binaries and CRDs they build, so they can overwrite each other's.
- To add a test, start from `tests/integration/suite/ports/daprd.go`. A new package must be imported by its parent package, or by `tests/integration/import.go` if it is directly under `suite/`, or it never runs.
- Don't put shared helpers under `tests/integration/suite/`. Write them in-line, or add them to `tests/integration/framework/` when several tests need them, usually as a method on the process they drive.

### E2E and performance tests

These need a cluster and normally run in CI. See [running-e2e-test.md](tests/docs/running-e2e-test.md) and [running-perf-tests.md](tests/docs/running-perf-tests.md).

## Lint, format and generated code

| Command | When |
|---|---|
| `make lint` | Before every push. Use the golangci-lint version given in the `Makefile`; others report different errors. |
| `make lint-fix` | To fix what can be fixed automatically |
| `make format` | To run `gofumpt`, `goimports` and `go mod tidy` for all modules |
| `make modtidy` | After changing dependencies |
| `make init-proto`, then `make gen-proto` | After changing `dapr/proto/`. The `Makefile` has the required `protoc` version. |
| `make code-generate` | After changing types in `pkg/apis/`. Then copy the CRDs to `charts/dapr/crds/`, keeping the `conversion` section of `subscription.yaml`, as described in [developing-dapr.md](docs/development/developing-dapr.md). |

Commit generated files with the change that needs them, and don't edit them by hand. The one exception is the `conversion` section of `charts/dapr/crds/subscription.yaml`, which `controller-gen` doesn't produce.

## Code conventions

- **Scope:** keep the diff to what the issue needs. Leave unrelated refactoring and formatting out.
- **License header:** every new Go file starts with the Apache 2.0 header, with the current year. Copy it from an existing file.
- **Imports:** three groups, in order: standard library, external packages, `github.com/dapr/...`.
- **Logging:** use `github.com/dapr/kit/logger`, for example `logger.NewLogger("dapr.mypackage")`.
- **Errors:** use the standard `errors` package. For errors returned by Dapr APIs, follow [pkg/api/errors/README.md](pkg/api/errors/README.md).
- **Test assertions:** use `testify`, with `require` by default and `assert` only when the test should carry on after a failure. Prefer table-driven tests.
- **Preview features:** put them behind a feature flag. See [preview-features.md](docs/development/preview-features.md).
- **Dependencies:** `.golangci.yml` lists packages that aren't allowed and what to use instead.

## Issues

- Search open and closed issues first, and comment on an existing one rather than filing a duplicate.
- Pick the type that fits (bug, proposal, discussion or question) as described in [CONTRIBUTING.md](CONTRIBUTING.md#issue-types), and fill in its template from `.github/ISSUE_TEMPLATE/`.
- For a bug, give the Dapr version, the expected and actual behaviour, and steps that reproduce it. Separate what you observed from what you suspect.
- Never report a security vulnerability in a public issue. Follow the [security reporting process](https://docs.dapr.io/operations/support/support-security-issues).

## Pull requests

- Start from an issue that sets out what the change should do, and reference it in the description.
- Sign off every commit with `git commit -s`. The DCO check fails without it.
- Fill in `.github/pull_request_template.md`. Only tick what you have done.
- Open an issue or pull request in dapr/docs when a change affects users.

Before opening one, check that:

- [ ] `make build` and `make lint` pass
- [ ] Unit tests and the affected integration tests pass
- [ ] New files have the license header
- [ ] `go.mod`, `go.sum` and generated files are up to date

## Reviewing pull requests

- Keep the top-level summary to two or three sentences.
- Don't include per-file summary tables or a "Pull request overview" section.
- Only comment on actual issues.
