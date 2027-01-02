# archive

A Go package that turns a directory tree into a **deterministic tar+zstd
archive** and back. [Hakoniwa](https://github.com/illumination-k/hakoniwa) uses it for the checkpoints of its
sandboxes.

Pre-1.0: the API and the archive format may still change without notice. It
needs a Unix-like system.

## Contract

- **Deterministic**: the same tree gives the same bytes, so the SHA-256 tells
  whether anything changed. Access times, and the times of directories and
  symlinks, do not count as changes. Another version of this module or of its
  zstd library may give other bytes.
- **Round trip**: `Extract` restores what `Create` archived, and archiving the
  result gives the same bytes again. What is kept:
  - regular files with content, permissions and modification time;
  - directories with permissions;
  - symlinks as they are, also dangling ones and those pointing outside;
  - hard links between files of the tree.
- **Entry names** start with `workspace/` (the constant `Root`), whatever the
  directory is called: `a/b` in the tree is `workspace/a/b` in the archive. The
  directory itself has no entry. `Extract` strips the prefix and refuses archives
  with other names.
- **Not kept**: ownership, xattrs, setuid, setgid and sticky bits, the times of
  directories and symlinks, FIFOs, sockets and devices.
- **Nothing is left out by default, not even secrets.** See
  [Patterns](#patterns).
- **Safe to extract**: nothing is ever written outside the destination, also not
  through a symlink. Archives that `Create` would not produce are refused.

Nothing may write to the tree during `Create`. `Extract` needs an empty
directory that nobody else uses, and **leaves it partially filled if it fails**.

## Usage

```go
opts := archive.Options{
	MaxBytes: 2 << 30,
	MaxFiles: 1_000_000,
	Patterns: archive.SecretsPatterns(), // without it, secrets are archived too
}

// The archive is a new file in tempDir, which must be outside of dir. Remove it
// when done; if Create fails there is none.
file, err := archive.Create(ctx, dir, tempDir, opts)
if err != nil {
	return err
}
defer os.Remove(file.Path)
fmt.Printf("%x: %d bytes, %d files\n", file.SHA256, file.Size, file.FileCount)

r, err := os.Open(file.Path)
if err != nil {
	return err
}
defer r.Close()
return archive.Extract(ctx, r, emptyDir, opts)
```

## Patterns

`Options.Patterns` is an ordered list of rules for what `Create` leaves out:

```go
opts.Patterns = append(archive.SecretsPatterns(), "*.log", "node_modules", "!release.log")
```

- **The last matching rule wins.** A rule leaves out what it matches; with a
  leading `!` it keeps it, as an exception to earlier rules. What no rule matches
  is kept, so a list of only `!` rules leaves out nothing.
- **Rules match names, at any depth**, with the syntax of
  [`path.Match`](https://pkg.go.dev/path#Match): `*.log` also matches `a/b/x.log`.
  A pattern with slashes is compared with as many last elements of the path:
  `.kube/config` matches `a/.kube/config`, but not `a/config`. Slashes in a
  character class, as in `[a/]`, do not count and match nothing. For a name that
  really starts with `!`, write `\!`.
- **A directory is left out with everything in it.** No `!` rule can bring back
  something inside: with `logs` and `!keep.log`, `logs/keep.log` is left out. Only
  an exception for the directory itself, `!logs`, keeps it.
- **Only `Create` uses them.** `Extract` restores all that is in the archive.
- **Bad patterns are errors**: `Create` fails with a `PatternError` if the
  syntax is wrong, or if the pattern could never match because an element is empty,
  `.` or `..`, as in `.ssh/` and `./.env`, or because a slash is escaped (`\/`).

**Without patterns everything is archived**, including `.env` files and private
keys. `SecretsPatterns()` returns rules against that: they leave out files that
look like secrets, such as `.env`, `*.key`, `.npmrc`, `.ssh` and `.aws`, but keep
templates such as `.env.example`. The full list is in [archive.go](archive.go). It
goes by names only, so it cannot find every secret. Rules added after it take
precedence.

The archive does not tell which patterns were used. Record that elsewhere if it
matters, as Hakoniwa does in its manifests.

## Limits

`Create` and `Extract` both enforce the limits in `Options`, and fail with the same errors. So
what was created under some limits can be extracted under them. **0 means
unlimited**, which is not advisable for archives from others. Negative limits fail
with `ErrInvalid`.

| Field           | Limits                                               | Error             |
| --------------- | ---------------------------------------------------- | ----------------- |
| `MaxBytes`      | the whole uncompressed tar stream, including headers | `ErrTooLarge`     |
| `MaxFiles`      | all entries, including directories                   | `ErrTooManyFiles` |
| `MaxSingleFile` | the size of each regular file                        | `ErrFileTooLarge` |

`Extract` checks while it reads and stops at the first excess. It counts the
bytes that it really copies, not only the sizes in tar headers. `MaxBytes` also
limits the sum of the file sizes, as sparse files expand to more than they occupy
in the archive. These are two separate accounts, each of up to `MaxBytes`: one for
the tar stream and one for file contents. So a crafted archive can make `Extract`
process up to about twice `MaxBytes` in total, though never write more than
`MaxBytes` of file contents.

**`MaxFiles` is not compared with `File.FileCount`**: the limit also counts
directories, since each costs an inode and memory like an empty file, but
`FileCount` does not report them.

An entry is checked for validity before it is counted, so one that is both invalid
and over `MaxFiles` or `MaxSingleFile` gives `ErrInvalid`.

## Errors

`errors.Is` tells what kind of failure it is, and `errors.As` gives the details:

| `errors.Is`          | `errors.As`     | Meaning                                                                                    |
| -------------------- | --------------- | ------------------------------------------------------------------------------------------ |
| `ErrTooLarge`        | `*LimitError`   | `MaxBytes` is exceeded                                                                     |
| `ErrTooManyFiles`    | `*LimitError`   | `MaxFiles` is exceeded                                                                     |
| `ErrFileTooLarge`    | `*LimitError`   | `MaxSingleFile` is exceeded                                                                |
| `ErrInvalid`         | `*InvalidError` | the archive is damaged or not one that `Create` would ever produce, or a limit is negative |
| `path.ErrBadPattern` | `*PatternError` | a rule in `Patterns` is bad                                                                |

```go
var limitErr *archive.LimitError
if errors.As(err, &limitErr) {
	fmt.Println(limitErr.Kind, limitErr.Limit, limitErr.Actual, limitErr.Entry)
}
```

- `LimitError` has the `Kind` of limit (`LimitBytes`, `LimitFiles` or
  `LimitSingleFile`), the `Limit` and the `Actual` value. That is the value at which
  work stopped, not the total of the tree or archive.
- `InvalidError` has a message, `Msg`, and the cause, `Err`, if there is one.
- `PatternError` has the `Pattern` as given, including a leading `!`, and the cause,
  `Err`.

`Entry` in the first two is the name in the archive, as in `workspace/a/b`. It is
empty if the error belongs to no particular entry, as when `MaxBytes` is exceeded
between two of them. In an `InvalidError` it comes from the archive unchecked, so do
not use it as a path.

Other errors come from the file system, the reader or the context. Error messages
may change, so do not parse them.

## Releasing

This module and the root module, `github.com/illumination-k/hakoniwa`, live in one
repository but have tags of their own. Until this module is tagged for the first
time, the root module requires `v0.0.0`, which does not exist, so it only builds
inside the repository. The order matters:

1. Tag this module, with its directory as prefix, and push the tag:

   ```bash
   git tag archive/vX.Y.Z
   git push origin archive/vX.Y.Z
   ```

2. Make the root module require that version, which now exists. `go get` would fail
   the first time, as it looks for `v0.0.0`.

   ```bash
   go mod edit -require=github.com/illumination-k/hakoniwa/archive@vX.Y.Z
   GOWORK=off go mod tidy
   GOWORK=off go build ./...   # as users get it, without the local archive/
   ```

   The first time, also remove the `replace` from `go.work`:

   ```bash
   go work edit -dropreplace=github.com/illumination-k/hakoniwa/archive@v0.0.0
   ```

3. Commit that, and only then tag the root module (`vX.Y.Z`).

`go.work` in the root of the repository makes both modules use each other's local
code. It is for development only: it affects neither those who import a module nor
`go install github.com/illumination-k/hakoniwa/cmd/hakoniwa@vX.Y.Z`. The `replace`
belongs there and not in the root `go.mod`, as `go install` with a version refuses
modules whose `go.mod` has one.
