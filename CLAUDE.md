# AGENTS Guideline

This repository is pre-alpha and under active development. The API is not stable and may
change without a major version bump, so backwards compatibility is not guaranteed at this
stage. Prefer iterating quickly and making breaking changes as needed.

## Policy

Follow the YAGNI, SOLID, DRY, and KISS principles in all code and documentation.
Prioritize simplicity, readability, and maintainability over cleverness or optimization.
Avoid premature optimization and over-engineering.

Hakoniwa is a Go library (ephemeral sandboxes plus filesystem checkpoint generations on
object storage) with a thin server on top. It assumes Kubernetes and S3-compatible storage,
nothing cloud-specific. Sandboxes are plain Pods; isolation is Kata, selected by
RuntimeClass, and must stay orthogonal to the storage design. Do not grow a CRD, a
database dependency or a general-purpose checkpoint engine.

## Architecture

- The root package holds the contracts and the core logic. It imports only the standard
  library: client-go and cloud SDKs stay in the implementation packages.
- Only `StateStore`, `ObjectStore` and `Runtime` (`interfaces.go`) are replaceable. Do not
  add extension points for anything else.
- Every durable write is the conditional creation of a new object. Never overwrite one.
- Storage backends must pass `internal/storetest`. Do not skip or weaken a case to make a
  backend pass; see README.md for running it against real storage. The only exception is a
  skip that follows from a recorded design decision about a limitation of the service
  itself and states the reason (`storetest.RunUnbound`).
- The design is in `docs/DESIGN.md`.

## Development Process

Run `mise install` first to install the toolchain and project tools. Everything is
defined in the single `mise.toml`: tools plus the `*:base`, `*:gha` and `*:golang`
task families, with `fmt` / `lint` / `test` / `ci` aggregators on top.

At the end of a session, run `mise run ci` and make sure it passes. Use the narrower
tasks while iterating:

```bash
mise run fmt      # Format
mise run lint     # Lint and policy checks
mise run test     # Tests
mise run ci       # Full required verification
```

## Tools

All tools are managed by mise. Run `mise install` to install them.

| Tool          | Purpose                        |
| ------------- | ------------------------------ |
| uv            | Python package manager         |
| dprint        | Code formatter                 |
| prek          | Pre-commit hook runner         |
| shfmt         | Shell script formatter         |
| actionlint    | GitHub Actions linter          |
| zizmor        | GitHub Actions security linter |
| shellcheck    | Shell script linter            |
| ghalint       | GitHub Actions linter          |
| pinact        | Pin GitHub Actions versions    |
| go            | Go toolchain                   |
| golangci-lint | Go linter suite and formatter  |
| govulncheck   | Go vulnerability scanner       |
