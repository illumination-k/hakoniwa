# Hakoniwa（箱庭）

A simple sandbox for AI agents. Pre-alpha: everything planned for v1 is there,
but the API may still change, and it has not been run on Kata Containers or on
the real Azure yet.

Hakoniwa does one thing: **ephemeral sandboxes with filesystem checkpoint
generations**. At turn boundaries the workspace is saved as a generation on
object storage, so a session can be resumed or rolled back without keeping a
disk attached. Sessions themselves belong to the caller, who chooses their IDs
and decides when they end.

It is a **Go library** first. `hakoniwa serve` is a thin server that exposes the
same operations over REST for callers not written in Go.

What it builds on:

- **Execution**: plain Pods on any Kubernetes cluster.
- **Isolation**: Kata Containers, selected by RuntimeClass. Isolation stays
  orthogonal to the storage design.
- **Storage**: S3-compatible object storage. No database is needed and no
  cloud-specific service is assumed.

The archive format is a Go module of its own in [archive/](archive/README.md)
(`github.com/illumination-k/hakoniwa/archive`), usable without the rest.

The full design is in [docs/DESIGN.md](docs/DESIGN.md) (Japanese).

## Scope of v1

What is there:

- the session operations below, as a Go library and over REST;
- checkpoints of the workspace that store only what changed, as tar+zstd
  archives;
- takeover of running sandboxes, and of a running exec, after a restart;
- background work: suspending idle sandboxes, noticing lost ones, deleting
  expired sessions, stray Pods, old state records and unused chunks of archives;
- limits per session, and on running sandboxes per namespace;
- one API key per namespace.

Left for v1.1 or later:

- directories other than the workspace in checkpoints, such as parts of a
  separate home directory;
- `If-None-Match: *` for `PUT /v1/sessions/{id}`, and paging of the session
  list;
- a limit on sandboxes in the whole cluster, and queueing instead of refusing;
- limits on stored sessions, stored bytes and the creation rate of a namespace;
- two API keys per namespace, for rotation without an interruption;
- giving up sessions that stay suspended for 30 days: their data is kept until
  they are destroyed.

Not planned: memory snapshots / CRIU, inbound publishing, GPUs, concurrent
execs in a session, forking a session from a generation (restore is
same-session rollback only), and a highly available server.

## Guarantees

- **A generation is complete or does not exist.** Creating its manifest is the
  commit, and that happens only after everything it needs was stored. Later
  corruption is noticed on restore, which then fails and leaves the session as it
  was. Generations share what did not change between them, so one damaged object
  can affect several.
- **Changes are never lost silently.** A session that lost its sandbox, or may
  have lost changes with it, is suspended as not clean: `Ensure` refuses to
  resume it, and only an explicit `Restore` goes on from the last checkpoint.
- **What is not in a checkpoint is lost with the sandbox**, for example when a
  node fails.
- **An exec with an `exec_id` runs at most once per sandbox** as long as it is
  among the last 32. After a restart of the server it goes on, and the same ID
  returns its result.
- **Two writers cannot overwrite each other**: every durable write is the
  conditional creation of a new object. The loser stops for good.

Uploads differ by storage:

| What is uploaded                          | S3-compatible storage    | Azure Blob Storage                 |
| ----------------------------------------- | ------------------------ | ---------------------------------- |
| replaces an existing object               | only by the same content | refused                            |
| has another size than announced           | refused                  | noticed before the commit          |
| has other content of the announced length | refused                  | noticed only on restore: data loss |
| verified with                             | RustFS 1.1.0             | Azurite, not the real service      |

## Session operations

`hakoniwa.Manager` is the whole API. A turn is usually `Ensure`, any number of
`Exec`, then `Checkpoint`.

- `Ensure` creates a session or resumes it from its latest checkpoint. It
  refuses with `ErrRollbackRequired` if that would lose changes, and with
  `ErrSessionDestroyed` for a destroyed ID unless asked to reattach.
- `Exec` never resumes a session: it fails with `ErrSessionSuspended`.
- `Checkpoint` saves the workspace as a new generation if it changed, which
  includes writing the same content again. An empty workspace is generation 0,
  which always exists. It uploads what changed since the head, and now and then
  more of it, to keep the number of layers small. How that works is in
  [docs/DESIGN-layers.md](docs/DESIGN-layers.md) (Japanese).
- `Restore` starts a new sandbox from any generation and switches to it. This
  is the only way to go on after losing changes. By default (`keep_current:
  true` over REST) it first saves the current workspace as a `pre_restore`
  generation. **If it fails after that, the head is the `pre_restore`
  generation**, as the sandbox goes on with just that content. So repeat a
  failed restore with the number of the generation, not with `"head"`, which
  means another one by then.
- `Destroy` stops the sandbox and keeps the data for up to seven days.

`Manager.Run` does the background work and has to run all the time; until it has
found out which sandboxes exist, `List` fails with `ErrRebuilding` and `Ready` is
false. In short:

- A session that nobody used for its idle timeout (30 minutes unless set) is
  saved and suspended, so `Ensure` resumes it without a loss. If saving fails,
  the sandbox stays and this is tried again every 5 minutes.
- After 24 hours a sandbox is suspended in the same way even if it is in use,
  but not during an operation. If saving fails then, its changes are lost and
  the session is not clean.
- Data of a destroyed session is deleted within an hour after its retention
  time. State records that were superseded and uploads that never became a
  generation go after 24 hours.
- A session whose sandbox is gone is suspended as `pod_lost`. It is clean if no
  exec was started since the head was committed or restored. A restart of the
  server loses that information, so a sandbox lost across one **always counts as
  not clean**, even if nothing ran. This is intended: a needless `Restore` is
  better than changes lost silently.
- After a restart, a sandbox that does not answer for a minute counts as lost and
  is deleted.
- A Pod without a session is deleted 10 minutes after it was first seen, and
  superseded Pods of a session at once. If 5 or more Pods have no session and
  they are the majority, **no Pod is deleted** and an error is logged at every
  sweep: this looks like the wrong bucket. If it is the right one, delete the
  Pods by hand.

There must be one `Manager` per state store. One that finds another writer
stops for good with `ErrFenced`; restarting is up to the host process. A host
that learns by itself that it is not the only writer any more calls `Stop`.

## Extension points

The root package depends only on the standard library. What differs between
deployments is behind three interfaces:

| Interface     | Purpose                                | Implementations                               |
| ------------- | -------------------------------------- | --------------------------------------------- |
| `StateStore`  | Session state and generation manifests | `statestore/objstate` (object storage, no DB) |
| `ObjectStore` | The contents of generations            | `objectstore/s3`, `objectstore/azureblob`     |
| `Runtime`     | Sandboxes and access to their agent    | `runtime/kube` (plain Pods)                   |

To write your own:

- run the conformance suite of the interface in your tests:
  `statestore/statetest` for a `StateStore`, `objectstore/objecttest` for an
  `ObjectStore`, and `statestore/objstate/buckettest` for storage that `objstate`
  is to use;
- a `Runtime` starts `hk-agent` with what `runtime/agentboot` returns, and uses it to
  tell when the agent is up.

A storage service must provide:

- conditional creation (`If-None-Match: *`) where exactly one of several
  concurrent writers succeeds;
- reads and listings that reflect completed writes immediately;
- presigned uploads that reject content whose SHA-256 or length differs from
  what was signed.

### Weaker guarantees on Azure

`objectstore/azureblob` does not meet the last point: a shared-key SAS can
carry neither a checksum nor a length, so **Azure does not verify archives on
upload**. Whoever holds an upload URL can store any content under that one key.
What is left is:

- an upload can only create the blob, never replace it;
- a wrong size is noticed before the generation is committed (`HeadObject`);
- wrong content of the right size is noticed **only on restore**, when the
  content is checked against the SHA-256 in the manifest. By then, all
  generations that share it are lost; the corruption is detected, not prevented.

Treat the Azure preset as experimental. Use S3-compatible storage that passes
the full suite where this matters.

## Inside the sandbox

`hk-agent` (`cmd/hk-agent`) is PID 1 of the workload container. It runs
commands and moves the workspace to and from object storage through presigned
URLs; it has no storage credentials. What callers should know:

- **Processes do not outlive a command.** Everything a command leaves running
  is killed when it ends, so that checkpoints see a workspace at rest.
- **Only the workspace is saved**: regular files, directories and symlinks with
  their permissions. Ownership and special files are not, and `TMPDIR` is lost.
- **Files that look like secrets are not saved and are missing after a
  restore**, at any depth: `.env` and `.env.*` (but not `.env.example`,
  `.env.sample`, `.env.template` and `.env.dist`), `*.key`, `*.p12`, `*.pfx`,
  `id_rsa*`, `id_ed25519*`, `id_ecdsa*`, `id_dsa*`, `.envrc`, `.netrc`,
  `.git-credentials`, `.npmrc`, `.pypirc`, `.kube/config`,
  `.docker/config.json`, and everything in `.ssh`, `.gnupg`, `.aws` and
  `.azure`. A directory with such a name is left out as a whole, even if it is
  a Python environment called `.env`. Other secrets, such as private keys in
  `*.pem` files, are saved like any file.
- **The Pod is hardened**: user 1000 without privileges, a read-only root
  filesystem, no service account token. Only the workspace (also `HOME`) and
  `/tmp` are writable. If the container dies, for example because it runs out
  of memory, the sandbox is lost and with it everything since the last
  checkpoint.

## Shared volume (experimental)

With `shared_volume: on`, sandboxes have two more directories, to exchange files
with the caller. Without it, which is the default, nothing changes.

| In the sandbox    | On the volume                   | Sandboxes can  | Meant for                    |
| ----------------- | ------------------------------- | -------------- | ---------------------------- |
| `/shared/user`    | `user-shared`                   | read           | what the caller gives to all |
| `/shared/session` | `sessions/<session key>/shared` | read and write | what the session hands over  |

There is one ReadWriteMany volume per Hakoniwa namespace, created with
`user_volume_storage_class` (required) and `user_volume_size` (100Gi). The caller
mounts the same directories in a Pod of its own, the first one writable and the
second one with `readOnly: true` on the volume mount. Hakoniwa has no part in
that, and no API for these files. What the caller needs for its mounts is a
contract:

- **Claim**: `hk-user-<namespace>`, in the Kubernetes namespace of the sandboxes.
  `<namespace>` is the Hakoniwa namespace.
- **`subPath`**: `user-shared` and `sessions/<session key>/shared`.
- **Session key**: `hex(sha256(namespace + "/" + id)[:16])`, the first 16 bytes of
  the hash as 32 lowercase hex digits. `namespace` is the Hakoniwa namespace and
  `id` the session ID as it is, in its original case. In Go, this is
  `hakoniwa.SessionKey(namespace, id)`.

The workspace is the same as without it. What is different in `/shared`:

- **Checkpoints do not include it.** `Restore` does not roll it back, and a
  checkpoint after changes in `/shared` only is `unchanged`. A symlink from the
  workspace is saved as a link, without what it points to.
- **Nothing deletes it**, not even `Destroy` with `retain_seconds=0`: how to clean
  up is not decided yet. A session that is created again with the same ID finds
  the old files in `/shared/session`. Delete them or the claim by hand.
- **Writes are not atomic.** Readers can see half a file, and during a `Restore`,
  or if its node is cut off, an old sandbox can still write. Write to another name
  and rename it, and do not rely on another node seeing a change at once.
- **Do not trust what is in `/shared/session`.** Symlinks there point to files of
  whoever follows them, so do not follow them when copying (`cp -P`).
- **All sessions of the namespace can read `/shared/user`**, so it is no place for
  secrets of one of them.
- **They also share the space.** There is no limit per session, and how strictly
  `user_volume_size` is enforced is up to the storage.
- **The volume must let user 1000 write to directories that the kubelet creates.**
  It creates missing `subPath` directories as root of the node (`nobody` on NFS
  with `root_squash`), with the mode of the root of the volume. So it is not
  enough that user 1000 can write to that root, for example as its owner:
  - If the driver supports `fsGroup`, Kubernetes takes care of it. It does so only
    if the root of the volume does not match yet (`fsGroupChangePolicy:
    OnRootMismatch`), as going through all files at every start of a sandbox
    would be slow. Modes of files that are added later are not corrected.
  - If it does not, like many ReadWriteMany drivers, either give the root of the
    export mode 0777, or have the NFS server map everyone to user 1000
    (`all_squash,anonuid=1000,anongid=1000`).

Sessions cannot start while the claim is unusable: if it is being deleted, has lost
its volume, belongs to another `instance_id`, is not ReadWriteMany, is a block
volume, or has another storage class than configured. A new `user_volume_size` is
only used for new claims.

## Limits

Values marked with a setting can be changed in the server configuration; the
library has them in `hakoniwa.Limits`.

| Limit                                 | Default               | Setting                                   | When exceeded             |
| ------------------------------------- | --------------------- | ----------------------------------------- | ------------------------- |
| running sandboxes per namespace       | 20                    | `max_sandboxes`                           | 429 for starting one      |
| lifetime of a sandbox                 | 24 h                  | `sandbox_lifetime_seconds`                | suspended                 |
| idle timeout                          | 30 min (5 min to 4 h) | `min_idle_timeout_seconds`                | suspended                 |
| uncompressed checkpoint               | 2 GiB                 | `max_workspace_bytes`                     | 429 for the checkpoint    |
| files and directories in a checkpoint | 1,000,000             | `max_workspace_files`                     | 429 for the checkpoint    |
| generations per session               | 50 and 20 GiB         | `max_generations`, `max_generation_bytes` | old ones are deleted      |
| environment of a session              | 256 variables, 32 KiB |                                           | 400                       |
| environment of an exec                | 256 variables, 32 KiB |                                           | 400                       |
| labels                                | 16, 4 KiB             |                                           | 400                       |
| exec                                  | 1 at a time, 30 min   |                                           | 409; stopped              |
| output and input of an exec           | 1 MiB per stream      |                                           | only the end is kept; 400 |

`max_sandboxes` applies whenever a sandbox is started: to create, reattach,
resume or restore a session. The sandbox that a restore replaces does not count.
The error has `scope`, `limit` and `current` (the other sessions with a sandbox)
in its `details`.

## Server

`hakoniwa serve` needs Kubernetes and a bucket. It keeps a Lease, so that there
is only one writer: a server without it answers 503, and one that loses it
exits. `/readyz` answers 200 once the server has the Lease and knows which
sandboxes exist.

```bash
for target in server agent sandbox; do
  docker build --target "$target" -t "<registry>/hakoniwa-$target:<tag>" . # and push
done
kubectl apply -f deploy/namespaces.yaml
key="$(openssl rand -hex 32)" # the API key of namespace "acme"
kubectl create secret generic hakoniwa-server -n hakoniwa-system \
  --from-literal=HAKONIWA_POD_TOKEN_SECRET="$(openssl rand -hex 32)" \
  --from-literal=HAKONIWA_API_KEYS="{\"acme\":\"$(printf %s "$key" | sha256sum | cut -d' ' -f1)\"}" \
  --from-literal=AWS_ACCESS_KEY_ID=... --from-literal=AWS_SECRET_ACCESS_KEY=...
kubectl apply -k deploy
```

Before the last step, adapt `deploy/`:

- `config.yaml`: storage, images and `runtime_class`. Without a runtime class
  sandboxes share the kernel of the node. `cmd/hakoniwa/config.go` lists all
  settings; each can also be a `HAKONIWA_<NAME>` variable, which wins.
- `instance_id` in `config.yaml` is optional but recommended. The first start
  records the ID of the installation in the bucket (`_hakoniwa/instance.json`), a
  random one if it is not set. A server whose setting differs refuses to start,
  which is what notices a wrong bucket. Pods carry the ID as the label
  `hakoniwa.io/instance`, and those with another one are left alone.
- `networkpolicy.yaml`: the address of the storage. The policy only works if the
  network plugin of the cluster enforces it.
- `deployment.yaml`: the image.

The server speaks plain HTTP. Put something that terminates TLS in front of it.

### API

Requests carry `Authorization: Bearer <key>`. The key decides the namespace, and
sessions of others do not exist (404).

| Request                              | Body                                                                                     |
| ------------------------------------ | ---------------------------------------------------------------------------------------- |
| `PUT /v1/sessions/{id}`              | `env`, `labels`, `idle_timeout_seconds`, `on_destroyed` (`"reject"` or `"reattach"`)     |
| `GET /v1/sessions/{id}`              |                                                                                          |
| `GET /v1/sessions?phase=READY`       |                                                                                          |
| `DELETE /v1/sessions/{id}`           | none; `?retain_seconds=` (7 days; 0 deletes at once)                                     |
| `POST /v1/sessions/{id}/exec`        | `command` (argv), `exec_id`, `cwd`, `env`, `stdin`, `timeout_seconds`                    |
| `GET /v1/sessions/{id}/execs/{exec}` |                                                                                          |
| `POST /v1/sessions/{id}/checkpoints` | `label`                                                                                  |
| `GET /v1/sessions/{id}/generations`  |                                                                                          |
| `POST /v1/sessions/{id}/restore`     | `gen` (a number, `"head"`, or 0 for an empty workspace), `keep_current` (default `true`) |

- `stdin`, `stdout` and `stderr` are base64, as they need not be text.
- Operations wait up to `wait_seconds` (1 to 60, default 60; for `DELETE` in the
  query). If that is not enough, the answer is **202** and the operation goes
  on: follow `current_op` and `last_op` of the session, or the exec by its
  `exec_id`.
- Failures are `{"error": {"code", "message", "retryable", "details"}}`, such as
  409 `session_suspended`, `rollback_required`, `spec_conflict` and
  `session_busy`, 410 `session_destroyed`, 429 `quota_exceeded`, or 503
  `rebuilding` for the session list right after a start. The codes are
  in `internal/httpapi/errors.go`.
- Sessions have `idle_deadline` and `pod_deadline`, which is when the sandbox
  reaches its lifetime. Errors in `last_op` and `last_checkpoint_error` start with
  the same codes as failures.
- Unknown fields are refused.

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

### Verification

- **Property tests** with [rapid](https://pgregory.net/rapid) are part of
  `mise run test`. They compare a `Manager` with a model over random operations
  on a session (`property_test.go`), and check that archives of random trees are
  deterministic and can be restored (`archive`). A failure prints the
  flags that reproduce it; `-rapid.checks=1000` searches longer.
- **Mutation tests** with [mutrim](https://github.com/illumination-k/mutrim) show
  which changes to the root package, `internal/agent`,
  `statestore/objstate` and `archive` no test notices. They are informational: CI runs them weekly and on demand, not
  for pull requests, and no score fails the job. To run them locally, which is
  slow, use the task below. It prints a JSON summary and writes the details to
  `.mutrim/`, such as `mutation-report.html`.
  - Only one mutant per source line is run, so the score is that of a sample.
  - Read the score as an upper bound. A mutant that exceeds the time limit of
    10 s, which `mutrim test` has no option for, is a `timeout` and counts as
    killed, although it may just have been slow. A `run_error`, where the test
    process died without a failed test, counts neither as killed nor as survived.

```bash
mise run verify:mutrim
```

- **Known bugs stay caught**: [mutrim.extra.json](mutrim.extra.json) lists ways to
  break the code that a test must notice. `mise run verify:mutants` tries each of them
  in well under a minute, and CI does so for pull requests. It fails if no test notices
  one, or if an entry no longer applies because its code changed: then adapt the entry.
  Add one for every bug worth a regression test.

### Storage conformance tests

`go test ./...` runs the conformance suites against an in-memory store. To run it against real storage, point it at an existing
bucket. It writes under random prefixes and cleans up after itself.

```bash
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
HK_TEST_S3_ENDPOINT=http://127.0.0.1:9000 HK_TEST_S3_BUCKET=hakoniwa-test \
  HK_TEST_S3_REGION=us-east-1 \
  go test -count=1 -run TestConformance ./objectstore/s3

HK_TEST_AZURE_CONTAINER_URL=http://127.0.0.1:10000/<account>/<container> \
  HK_TEST_AZURE_ACCOUNT_NAME=... HK_TEST_AZURE_ACCOUNT_KEY=... \
  go test -count=1 -run TestConformance ./objectstore/azureblob
```

The Azure preset is verified against
[Azurite](https://github.com/Azure/Azurite). The cases that require the storage
to verify SHA-256 and length are skipped as unsupported by design, and replaced
by cases for the guarantees listed above. Azurite may differ from the real
service in details such as conditional creation; running the suite against a
real account (`https://<account>.blob.core.windows.net/<container>`) remains
optional.

### Kubernetes e2e

`test/e2e/run.sh` deploys the server, RustFS and Azurite into a
[kind](https://kind.sigs.k8s.io/) cluster and runs the Go tests in `test/e2e`
(build tag `e2e`) against it: all of them on RustFS, the checkpoint part again
on Azurite, and all of them again with the shared volume. That is on an NFS server
in the cluster, so the host needs the kernel modules `nfs` and `nfsv4`. Sandboxes
use runc there, so it says nothing about Kata. CI runs it whenever the code,
images or manifests change.

```bash
kind create cluster
mise run e2e
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
