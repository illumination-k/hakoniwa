# AGENTS Guideline

This repository is pre-alpha and under active development. The API is not stable and may
change without a major version bump, so backwards compatibility is not guaranteed at this
stage. Prefer iterating quickly and making breaking changes as needed.

## Policy

Follow the YAGNI, SOLID, DRY, and KISS principles in all code and documentation.
Prioritize simplicity, readability, and maintainability over cleverness or optimization.
Avoid premature optimization and over-engineering.

Hakoniwa builds only the checkpoint layer itself (ephemeral sessions, filesystem
checkpoint generations on object storage). Isolation (Kata) and sandbox lifecycle
(kubernetes-sigs/agent-sandbox) are external and must stay orthogonal to the storage
design. Do not grow a generic CRD or a general-purpose checkpoint engine.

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
