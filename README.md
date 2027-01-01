# Hakoniwa（箱庭）

A simple sandbox for AI agents. Pre-alpha; the design is still being written.

Hakoniwa builds exactly one thing itself: the **checkpoint layer**. A session
is ephemeral, and at turn boundaries its workspace (plus selected home
directories) is snapshotted into generations on object storage, so a session
can be rolled back or resumed without keeping a disk attached.

Everything else is bought, not built:

- **Execution**: Kubernetes (AKS) with
  [kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox)
  for sandbox lifecycle and warm pools.
- **Isolation**: Kata Containers (RuntimeClass). Isolation is a separate
  concern and stays orthogonal to the storage design.

Deliberately out of scope for v1: memory snapshots / CRIU, inbound publishing
and auto-resume, GPUs, multiple agents per session, and forking a session from
a generation (restore is same-session rollback only).

## Development

The Go and GitHub Actions setup mirrors
[mutrim](https://github.com/illumination-k/mutrim): toolchain and tasks are
managed by [mise](https://mise.jdx.dev/) in a single `mise.toml`: base tasks
(formatting, pre-commit, GitHub Actions lint) and Go tasks (build / lint /
test) live side by side as `*:base`, `*:gha` and `*:golang` task families.

```bash
mise install
mise run ci    # fmt/lint/test across all task families
go run ./cmd/hakoniwa version
```

## License

Apache License 2.0. See [LICENSE](LICENSE).

## Kubernetes e2e

`test/e2e/run.sh` is the smoke-test template for the Kubernetes side: it
builds the `Dockerfile`, loads the image into a local
[kind](https://kind.sigs.k8s.io/) cluster, applies `deploy/job.yaml` (a Job
running `hakoniwa version`) and asserts on its logs. The E2E Kubernetes
workflow runs it on CI whenever the code, image or manifests change.

```bash
kind create cluster
mise run e2e
```
