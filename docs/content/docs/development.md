---
title: Development
description: Build distribyted from source, run its tests, and send a change.
weight: 7
---

For building distribyted from source or changing it.

## Prerequisites

- **Go**.
- **FUSE Support**:
    - **Linux**: `libfuse-dev` installed.
    - **Windows**: [WinFsp](https://github.com/winfsp/winfsp) installed.
    - **macOS**: [macFUSE](https://osxfuse.github.io/) installed.
- **C Compiler**: Needed for `cgofuse` (CGO) on Linux and macOS.

## Building from source

Common tasks live in `Taskfile.yml` and run through [Task](https://taskfile.dev/), which the project pins along with its other tools in `.forgego/`, so nothing needs installing beyond Go:

```bash
go tool -modfile=.forgego/task/go.mod task --list
```

The examples below shorten that to `task`: alias it, or install Task.

### 1. Build the binary
```bash
task build
```
This runs `go generate` and writes the binary to `bin/`, named for the version and platform.

### 2. Run from source
```bash
task start
```
This runs the application with `./distribyted-data/config/config.yaml` (ignored by git), or the config path you pass after `--` (`task start -- my-config.yaml`), which it takes as its one argument. If that file doesn't exist yet, distribyted generates it automatically from the built-in template (`web/templates/config_template.yaml`) on first run, with the user `admin` and a random password (read it from `http.pass` and `webdav.pass` in that file) for both the HTTP and WebDAV servers. See [Configuration](../configuration/) for details.

### 3. Run the tests

- `task test:short`: fast unit tests only (`-short`), no network access required. This is what CI runs on macOS and Windows, and what you should run locally for quick iteration.
- `task test`: the full suite, including the tests that run torrent clients against each other on localhost: the integration tests under `internal/testenv` (real clients, trackers and seeders) and the `internal/fs` tests that fetch a torrent from a seeder in the test process. None reaches the internet. The `internal/testenv` tests run in four processes side by side, as they mostly wait. CI only runs this on Linux. Expect this to take a few minutes.
- `task test:clients`: the qBittorrent-compatible API against [qbittorrent-api](https://github.com/rmartin16/qbittorrent-api), the Python client library, which it installs into `bin/clients`. Needs Python 3.10 or later, and the internet for that install alone. The other two skip this test.

The first two write `coverage.out` and a JUnit `junit-report.xml`. CI runs them with the race detector, except on Windows, which builds without cgo; do the same locally with `GOFLAGS=-race task test`.

Tests gated behind `testing.Short()` are skipped by `test:short`; look for `if testing.Short() { t.Skip(...) }` at the top of a test if you're not sure which lane it runs in.

## Directory structure

All packages below live under `internal/`, except the entry point:

- `cmd/distribyted/`: The main entry point of the application.
- `internal/fs/`: Core Virtual Filesystem (VFS) implementation.
    - `torrent.go`: Mapping torrents to files.
    - `container.go`: The root aggregation filesystem.
    - `storage.go`: In-memory tree structure for file metadata.
- `internal/torrent/`: Bridge to the `anacrolix/torrent` engine.
    - `client.go`: Torrent client initialization.
    - `server.go`: The "Server" mode implementation (Folder-to-Magnet).
- `internal/fuse/`: FUSE handler using `cgofuse`.
- `internal/webdav/`: WebDAV server implementation.
- `internal/http/`: Web dashboard and API handlers, including session-based authentication (`auth.go`) and the login page.
- `internal/auth/`: Shared constant-time credential comparison and failed-login limit, used by both the HTTP and WebDAV servers.
- `internal/config/`: Configuration parsing, defaults, and startup validation.

## Contributing

1. Fork the repository.
2. Create a new branch for your feature or bugfix.
3. Ensure your code follows existing patterns and is well-tested.
4. Run `task test:short` for quick feedback, and `task test` before submitting to also cover the integration tests. `task lint` formats the code and fixes what golangci-lint can.
5. Install the Git hooks once with `task hooks`: they format staged Go files on commit, lint on push, and check commit messages against Conventional Commits.
6. Submit a Pull Request.

## Continuous integration

`.github/workflows/.index.yml` runs on pull requests, pushes to `main`, a manual run, the `auto-merged` dispatch a Dependabot merge sends, and weekly. Each job but `changes`, `mac`, `clients` and `passed` calls one of forgego's pipelines, so a run page reads `<pipeline> / <stage>`:

| Job | Stages | When |
| --- | --- | --- |
| `changes` | | On a pull request: finds what it changes. Changes to the docs alone skip the Go checks. |
| `version` | `release` | On `main`: release-please keeps the release pull request open, and creates a draft release when it merges. |
| `service` | `lint`, `scan`, `test`, `test (windows)`, `test (macos)`, `build` | On a pull request, and again for a release. `lint` runs golangci-lint, `go mod tidy` and forgego's sync check; `scan` runs Gitleaks, OSV-Scanner and govulncheck; `test` runs `task test` with the race detector on Linux, and the Windows and macOS stages run `task test:short`. A pull request only gets the macOS stage when it changes the mount, the modules, `cmd/`, the Taskfile or the workflows. |
| `mac` | | For a release, from its start: runs `task test:short` and builds the binary on macOS. |
| `clients` | | On a pull request: `task test:clients`. |
| `image` | `build` | On a pull request: builds `build/Dockerfile` for linux/amd64. |
| `docker` | `push` | For a release, once `service` passes: builds the image for linux/amd64 and pushes `ghcr.io/apollogeddon/distribyted`. |
| `publish` | `package`, `assets (native)`, `assets`, `attest` | For a release, once `service` passes and `mac` is done: builds the binaries on Linux and Windows runners, attaches them and macOS's, `LICENSE` and `checksums.txt` to the draft, publishes it and attests where the files came from. |
| `website` | `lint`, `scan`, `test`, `build`, `check` | Every run but the weekly one: the Hugo site in `docs/`. |
| `pages` | `deploy` | On `main`: deploys the site to GitHub Pages. |
| `patch`, `patch (docs)` | `update` | Weekly, on a manual run and after a Dependabot merge: refreshes forgego's files through a pull request, in the repository and in `docs/`. |
| `passed` | | On a pull request: passes when every check did, so it's the one to require. |
| `merge` | `review`, `squash` | A Dependabot pull request: requests a review, and squash-merges it once the checks pass. |

## Builds for other platforms

distribyted can be cross-compiled, but `cgofuse` needs CGO on Linux and macOS, so building for macOS from Linux takes a cross-compiler such as `osxcross`. For Windows, build with `CGO_ENABLED=0`.
